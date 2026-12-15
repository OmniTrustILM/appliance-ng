package logship

import (
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"path"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/kube"
	"github.com/OmniTrustILM/appliance-ng/internal/platform"
)

// Paths in the collector's container.
const (
	configDir  = "/etc/log-collector"
	configFile = "config.yaml"
	secretDir  = configDir + "/secret"
	podLogs    = "/var/log/pods"
)

// Directories under HostDir.
const (
	checkpointDir = HostDir + "/checkpoints"
	queueDir      = HostDir + "/queue"
	compactionDir = HostDir + "/compaction"
)

// trustBundleFile is the Secret's file of the appliance trust bundle; no destination's file has its name.
const trustBundleFile = "trust-bundle.crt"

// The collector's components shared by every pipeline.
const (
	healthCheck    = "health_check"
	checkpoints    = "file_storage/checkpoints"
	queueStorage   = "file_storage/queue"
	fileReceiver   = "file_log"
	talosReceiver  = "tcp_log"
	memoryLimiter  = "memory_limiter"
	resourceAttrs  = "resource"
	componentAttr  = "transform/component"
	severityAttr   = "transform/severity"
	auditMark      = "transform/audit-mark"
	auditFilter    = "filter/audit"
	auditUnmark    = "transform/audit-unmark"
	syslogFields   = "transform/syslog"
	testAttribute  = "appliance.test"
	auditAttribute = "appliance.audit"
)

// Limits of the collector's memory, below the container's limit.
const (
	memoryLimitMiB = 400
	memorySpikeMiB = 80
	// queueSize leaves room in QueueBytes for the queue file's own overhead.
	queueSize = QueueBytes - 32<<20
)

// ilmAuditLogger is the logger of ILM's audit records.
const ilmAuditLogger = "com.otilm.core.service.impl.AuditLogServiceImpl"

// ExporterID is the collector's component ID of the exporter of destination d; its persistent queue follows it. The
// ID changes with the endpoint and the content, so that a changed destination never gets the backlog queued for
// another server or with other content.
func ExporterID(d v1alpha1.LogDestination) string {
	name := exporterName(d)
	switch d.Protocol {
	case v1alpha1.LogProtocolOTLPGRPC:
		return "otlp_grpc/" + name
	case v1alpha1.LogProtocolOTLPHTTP:
		return "otlp_http/" + name
	default:
		return "syslog/" + name
	}
}

// exporterName is the name of destination d's exporter: its name and a hash of its server and content.
func exporterName(d v1alpha1.LogDestination) string {
	sum := sha256.Sum256([]byte(d.Server() + "\x00" + cmp.Or(d.Content, v1alpha1.LogContentEverything)))
	return d.Name + "-" + hex.EncodeToString(sum[:4])
}

// queueFile is the name of the file in which the file_storage extension keeps the queue of exporter id.
func queueFile(id string) string {
	kind, name, _ := strings.Cut(id, "/")
	return "exporter_" + kind + "_" + name + "_logs"
}

// secretFile is the Secret's file of destination d's secret key. It is named after the exporter, so that a collector
// still running an older config finds no file of a changed server's credentials rather than sending them to the old
// server.
func secretFile(d v1alpha1.LogDestination, key string) string {
	return exporterName(d) + "-" + key
}

// The suffixes of a destination's files in the collector's Secret.
const (
	fileCA            = "ca.crt"
	fileCert          = "tls.crt"
	fileKey           = "tls.key"
	fileAuthorization = "authorization"
)

// secretFiles returns the files of the collector's Secret: each destination's CA, client certificate and
// Authorization header, and the trust bundle.
func secretFiles(in Inputs) (map[string][]byte, error) {
	files := map[string][]byte{}
	if len(in.TrustBundle) > 0 {
		files[trustBundleFile] = in.TrustBundle
	}
	for _, d := range in.Destinations {
		need := func(key string) ([]byte, error) {
			if v := d.Secret[key]; len(v) > 0 {
				return v, nil
			}
			return nil, fmt.Errorf("log destination %s: its secret has no %s", d.Name, key)
		}
		if d.CA == v1alpha1.LogCACustom {
			ca, err := need(v1alpha1.LogSecretCA)
			if err != nil {
				return nil, err
			}
			files[secretFile(d.LogDestination, fileCA)] = ca
		}
		if d.ClientCertificate {
			cert, err := need(v1alpha1.LogSecretCert)
			if err != nil {
				return nil, err
			}
			key, err := need(v1alpha1.LogSecretKey)
			if err != nil {
				return nil, err
			}
			files[secretFile(d.LogDestination, fileCert)], files[secretFile(d.LogDestination, fileKey)] = cert, key
		}
		if d.Protocol == v1alpha1.LogProtocolSyslog {
			continue
		}
		var header string
		switch d.Auth {
		case v1alpha1.LogAuthBearer:
			token, err := need(v1alpha1.LogSecretToken)
			if err != nil {
				return nil, err
			}
			header = "Bearer " + string(token)
		case v1alpha1.LogAuthBasic:
			user, err := need(v1alpha1.LogSecretUsername)
			if err != nil {
				return nil, err
			}
			header = "Basic " + base64.StdEncoding.EncodeToString([]byte(string(user)+":"+string(d.Secret[v1alpha1.LogSecretPassword])))
		default:
			continue
		}
		// The collector expands ${...} in what the file provider reads too.
		files[secretFile(d.LogDestination, fileAuthorization)] = []byte(escape(header))
	}
	return files, nil
}

// escape keeps the collector from expanding ${...} in a value it is given.
func escape(s string) string {
	return strings.ReplaceAll(s, "$", "$$")
}

// collectorConfig returns the collector's config.yaml: both receivers feed one pipeline per destination.
func collectorConfig(in Inputs) ([]byte, error) {
	exporters := map[string]any{}
	pipelines := map[string]any{}
	processors := sharedProcessors(in)
	for _, d := range in.Destinations {
		id := ExporterID(d.LogDestination)
		exporter, err := exporterConfig(d.LogDestination, len(in.TrustBundle) > 0)
		if err != nil {
			return nil, err
		}
		exporters[id] = exporter
		testFilter := "filter/test-" + d.Name
		processors[testFilter] = map[string]any{
			"error_mode": "ignore",
			"logs": map[string]any{"log_record": []any{
				fmt.Sprintf(`attributes[%q] != nil and attributes[%q] != %q`, testAttribute, testAttribute, d.Name),
			}},
		}
		chain := []any{memoryLimiter, resourceAttrs, componentAttr, severityAttr, testFilter}
		if d.Content == v1alpha1.LogContentAudit {
			chain = append(chain, auditMark, auditFilter, auditUnmark)
		}
		if d.Protocol == v1alpha1.LogProtocolSyslog {
			chain = append(chain, syslogFields)
		}
		pipelines["logs/"+d.Name] = map[string]any{
			"receivers":  []any{fileReceiver, talosReceiver},
			"processors": chain,
			"exporters":  []any{id},
		}
	}
	config := map[string]any{
		"extensions": map[string]any{
			healthCheck: map[string]any{"endpoint": fmt.Sprintf("${env:NODE_IP}:%d", HealthPort)},
			checkpoints: map[string]any{"directory": checkpointDir, "create_directory": true},
			queueStorage: map[string]any{
				"directory":        queueDir,
				"create_directory": true,
				"compaction": map[string]any{
					"directory":  compactionDir,
					"on_start":   true,
					"on_rebound": true,
				},
			},
		},
		"receivers":  receivers(),
		"processors": processors,
		"exporters":  exporters,
		"service": map[string]any{
			"extensions": []any{healthCheck, checkpoints, queueStorage},
			"pipelines":  pipelines,
			"telemetry": map[string]any{
				"logs": map[string]any{"encoding": "json"},
				"metrics": map[string]any{"readers": []any{map[string]any{"pull": map[string]any{"exporter": map[string]any{
					"prometheus": map[string]any{"host": "${env:NODE_IP}", "port": MetricsPort},
				}}}}},
			},
		},
	}
	return yaml.Marshal(config)
}

// receivers reads the pods' logs, without the collector's own, and Talos's service and kernel logs as JSON lines.
func receivers() map[string]any {
	return map[string]any{
		fileReceiver: map[string]any{
			"include":           []any{podLogs + "/*/*/*.log"},
			"exclude":           []any{podLogs + "/" + Namespace + "_*/*/*.log"},
			"include_file_path": true,
			"start_at":          "end",
			"storage":           checkpoints,
			"operators":         []any{map[string]any{"type": "container"}},
		},
		talosReceiver: map[string]any{
			"listen_address": fmt.Sprintf("127.0.0.1:%d", TalosPort),
			"operators": []any{
				map[string]any{
					"type":      "json_parser",
					"timestamp": map[string]any{"parse_from": `attributes["talos-time"]`, "layout_type": "gotime", "layout": "2006-01-02T15:04:05.999999999Z07:00"},
					"severity":  map[string]any{"parse_from": `attributes["talos-level"]`},
				},
				map[string]any{"type": "move", "from": `attributes["msg"]`, "to": "body"},
			},
		},
	}
}

// sharedProcessors returns the processors that do not depend on a destination.
func sharedProcessors(in Inputs) map[string]any {
	attr := func(key, value string) map[string]any {
		return map[string]any{"key": key, "value": value, "action": "upsert"}
	}
	container := `resource.attributes["k8s.container.name"]`
	namespace := `resource.attributes["k8s.namespace.name"]`
	component := `log.attributes["component"]`
	return map[string]any{
		memoryLimiter: map[string]any{"check_interval": "1s", "limit_mib": memoryLimitMiB, "spike_limit_mib": memorySpikeMiB},
		resourceAttrs: map[string]any{"attributes": []any{
			attr("appliance.name", escape(in.ApplianceName)),
			attr("appliance.version", escape(in.Version)),
			attr("host.name", "${env:NODE_NAME}"),
		}},
		componentAttr: map[string]any{
			"error_mode": "ignore",
			"log_statements": []any{
				fmt.Sprintf(`set(%s, %s) where %s != nil`, component, container, container),
				fmt.Sprintf(`set(%s, "postgresql") where %s == "postgres"`, component, container),
				fmt.Sprintf(`set(%s, "traefik") where %s == "traefik"`, component, namespace),
				fmt.Sprintf(`set(%s, "appliance-manager") where %s == %q and %s == "manager"`, component, namespace, kube.SystemNamespace, container),
				fmt.Sprintf(`set(%s, log.attributes["talos-service"]) where log.attributes["talos-service"] != nil`, component),
				fmt.Sprintf(`set(%s, "kernel") where log.attributes["facility"] != nil and log.attributes["talos-service"] == nil`, component),
				fmt.Sprintf(`set(%s, "log-shipping-test") where log.attributes[%q] != nil`, component, testAttribute),
			},
		},
		// A container's log line carries no severity of its own; a JSON line's level gives it, so that syslog
		// priorities and SIEM rules see the errors.
		severityAttr: map[string]any{
			"error_mode":     "ignore",
			"log_statements": severityStatements(),
		},
		// An audit pipeline keeps the appliance's audit, ILM's audit and its own test records; only the manager's
		// container and ILM's namespace are believed, so another pod cannot pass its records off as audit.
		auditMark: map[string]any{
			"error_mode": "ignore",
			"log_statements": []any{
				`set(log.cache["json"], ParseJSON(log.body)) where IsMatch(log.body, "^\\s*\\{")`,
				fmt.Sprintf(`set(log.attributes[%q], true) where log.cache["json"]["log.type"] == "audit" and %s == %q and %s == "manager"`, auditAttribute, namespace, kube.SystemNamespace, container),
				fmt.Sprintf(`set(log.attributes[%q], true) where %s == %q and log.cache["json"]["log"]["logger"] == %q and log.cache["json"]["log_record"]["audited"] == true`, auditAttribute, namespace, platform.Namespace, ilmAuditLogger),
				fmt.Sprintf(`set(log.attributes[%q], true) where log.attributes[%q] != nil`, auditAttribute, testAttribute),
			},
		},
		auditFilter: map[string]any{
			"logs": map[string]any{"log_record": []any{fmt.Sprintf(`attributes[%q] == nil`, auditAttribute)}},
		},
		auditUnmark: map[string]any{
			"log_statements": []any{fmt.Sprintf(`delete_key(log.attributes, %q)`, auditAttribute)},
		},
		// The syslog exporter builds its message from these attributes and ignores the body.
		syslogFields: map[string]any{
			"error_mode": "ignore",
			"log_statements": []any{
				`set(log.attributes["message"], log.body)`,
				fmt.Sprintf(`set(log.attributes["appname"], %s)`, component),
				`set(log.attributes["hostname"], resource.attributes["host.name"])`,
				// local4 at the record's severity; Talos's kernel records carry a priority of their own.
				`set(log.attributes["priority"], 165)`,
				`set(log.attributes["priority"], 163) where log.severity_number >= SEVERITY_NUMBER_ERROR`,
				`set(log.attributes["priority"], 164) where log.severity_number >= SEVERITY_NUMBER_WARN and log.severity_number < SEVERITY_NUMBER_ERROR`,
				`set(log.attributes["priority"], 166) where log.severity_number >= SEVERITY_NUMBER_INFO and log.severity_number < SEVERITY_NUMBER_WARN`,
				`set(log.attributes["priority"], 167) where log.severity_number >= SEVERITY_NUMBER_TRACE and log.severity_number < SEVERITY_NUMBER_INFO`,
			},
		},
	}
}

// severityStatements set the severity of a record without one from the level field of its JSON body.
func severityStatements() []any {
	levels := []struct{ number, pattern string }{
		{"SEVERITY_NUMBER_ERROR", "error|err|fatal|panic|critical"},
		{"SEVERITY_NUMBER_WARN", "warn|warning"},
		{"SEVERITY_NUMBER_INFO", "info|notice"},
		{"SEVERITY_NUMBER_DEBUG", "debug|trace"},
	}
	out := make([]any, 0, len(levels))
	for _, l := range levels {
		out = append(out, fmt.Sprintf(`set(log.severity_number, %s) where log.severity_number == SEVERITY_NUMBER_UNSPECIFIED and IsMatch(log.body, %q)`,
			l.number, `(?i)"level"\s*:\s*"(`+l.pattern+`)"`))
	}
	return out
}

// exporterConfig returns the exporter of destination d, with a persistent queue retried without limit.
func exporterConfig(d v1alpha1.LogDestination, trustBundle bool) (map[string]any, error) {
	tls := map[string]any{"insecure": false}
	switch {
	case d.CA == v1alpha1.LogCACustom:
		tls["ca_file"] = path.Join(secretDir, secretFile(d, fileCA))
	case trustBundle:
		tls["ca_file"] = path.Join(secretDir, trustBundleFile)
		tls["include_system_ca_certs_pool"] = true
	}
	if d.ClientCertificate {
		tls["cert_file"] = path.Join(secretDir, secretFile(d, fileCert))
		tls["key_file"] = path.Join(secretDir, secretFile(d, fileKey))
	}
	exporter := map[string]any{
		"tls": tls,
		"sending_queue": map[string]any{
			"enabled":    true,
			"storage":    queueStorage,
			"sizer":      "bytes",
			"queue_size": queueSize,
			"batch":      map[string]any{"flush_timeout": "1s", "min_size": 256 << 10, "max_size": 1 << 20},
		},
		"retry_on_failure": map[string]any{"enabled": true, "max_elapsed_time": 0},
	}
	if d.Protocol == v1alpha1.LogProtocolSyslog {
		host, port, err := net.SplitHostPort(d.Endpoint)
		if err != nil {
			return nil, fmt.Errorf("log destination %s: endpoint: %w", d.Name, err)
		}
		n, err := strconv.Atoi(port)
		if err != nil {
			return nil, fmt.Errorf("log destination %s: endpoint port %q: %w", d.Name, port, err)
		}
		exporter["endpoint"], exporter["port"] = escape(host), n
		exporter["network"], exporter["protocol"], exporter["enable_octet_counting"] = "tcp", "rfc5424", true
		return exporter, nil
	}
	exporter["endpoint"] = escape(d.Endpoint)
	if d.Auth == v1alpha1.LogAuthBearer || d.Auth == v1alpha1.LogAuthBasic {
		exporter["headers"] = map[string]any{
			"Authorization": "${file:" + path.Join(secretDir, secretFile(d, fileAuthorization)) + "}",
		}
	}
	return exporter, nil
}

// TestRecord is a Talos JSON line for the collector's Talos input that only destination name's pipeline delivers.
func TestRecord(name string) []byte {
	line, _ := json.Marshal(map[string]string{
		"msg":         "Test record from the appliance for log destination " + name,
		"talos-level": "info",
		"talos-time":  time.Now().UTC().Format(time.RFC3339Nano),
		testAttribute: name,
	})
	return append(line, '\n')
}
