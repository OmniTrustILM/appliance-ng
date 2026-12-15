package logship_test

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
	"github.com/OmniTrustILM/appliance-ng/internal/logship"
)

const (
	collectorImage = "docker.io/otel/opentelemetry-collector-contrib:0.167.0@sha256:1"
	busyboxImage   = "docker.io/library/busybox:1.38.0@sha256:2"
	secretDir      = "/etc/log-collector/secret/"
)

// secrets holds a value of every key of a destination's Secret; none of them may reach the ConfigMap.
var secrets = map[string][]byte{
	v1alpha1.LogSecretCA:       []byte("CUSTOM-CA-PEM"),
	v1alpha1.LogSecretCert:     []byte("CLIENT-CERT-PEM"),
	v1alpha1.LogSecretKey:      []byte("CLIENT-KEY-PEM"),
	v1alpha1.LogSecretToken:    []byte("s3cr3t-t0ken$x"),
	v1alpha1.LogSecretUsername: []byte("shipper"),
	v1alpha1.LogSecretPassword: []byte("pa55word"),
}

func destination(name, protocol, endpoint string) v1alpha1.LogDestination {
	return v1alpha1.LogDestination{Name: name, Protocol: protocol, Endpoint: endpoint,
		Content: v1alpha1.LogContentEverything, CA: v1alpha1.LogCAAppliance, Auth: v1alpha1.LogAuthNone}
}

func inputs(ds ...v1alpha1.LogDestination) logship.Inputs {
	in := logship.Inputs{ApplianceName: "appliance", Version: "0.1.0", Image: collectorImage, InitImage: busyboxImage}
	for _, d := range ds {
		in.Destinations = append(in.Destinations, logship.Destination{LogDestination: d, Secret: secrets})
	}
	return in
}

// rendered are the objects Render returns, typed.
type rendered struct {
	objects   []*unstructured.Unstructured
	account   corev1.ServiceAccount
	secret    corev1.Secret
	configMap corev1.ConfigMap
	daemonSet appsv1.DaemonSet
	config    map[string]any
}

func render(t *testing.T, in logship.Inputs) rendered {
	t.Helper()
	objs, err := logship.Render(in)
	if err != nil {
		t.Fatal(err)
	}
	r := rendered{objects: objs}
	for _, u := range objs {
		var into any
		switch u.GetKind() {
		case "ServiceAccount":
			into = &r.account
		case "Secret":
			into = &r.secret
		case "ConfigMap":
			into = &r.configMap
		case "DaemonSet":
			into = &r.daemonSet
		default:
			t.Fatalf("unexpected %s", u.GetKind())
		}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, into); err != nil {
			t.Fatal(err)
		}
	}
	if err := yaml.Unmarshal([]byte(r.configMap.Data["config.yaml"]), &r.config); err != nil {
		t.Fatal(err)
	}
	return r
}

// at returns the value at the keys' path in the config, failing when it is missing.
func (r rendered) at(t *testing.T, keys ...string) any {
	t.Helper()
	var v any = r.config
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("config: %s is not a map", strings.Join(keys, "."))
		}
		if v, ok = m[k]; !ok {
			t.Fatalf("config: %s is missing", strings.Join(keys, "."))
		}
	}
	return v
}

func (r rendered) has(keys ...string) bool {
	var v any = r.config
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return false
		}
		if v, ok = m[k]; !ok {
			return false
		}
	}
	return true
}

func TestRenderObjects(t *testing.T) {
	r := render(t, inputs(destination("siem", v1alpha1.LogProtocolSyslog, "siem.example.com:6514")))
	var kinds []string
	for _, u := range r.objects {
		kinds = append(kinds, u.GetKind())
		if u.GetNamespace() != logship.Namespace || u.GetName() != logship.Name {
			t.Errorf("%s %s/%s, want %s/%s", u.GetKind(), u.GetNamespace(), u.GetName(), logship.Namespace, logship.Name)
		}
		if _, ok := u.Object["status"]; ok {
			t.Errorf("%s carries a status", u.GetKind())
		}
	}
	if got := strings.Join(kinds, ","); got != "ServiceAccount,Secret,ConfigMap,DaemonSet" {
		t.Errorf("kinds %s", got)
	}
	if r.account.AutomountServiceAccountToken == nil || *r.account.AutomountServiceAccountToken {
		t.Error("the service account automounts its token")
	}
}

func TestDaemonSet(t *testing.T) {
	r := render(t, inputs(destination("siem", v1alpha1.LogProtocolSyslog, "siem.example.com:6514")))
	pod := r.daemonSet.Spec.Template.Spec
	if !pod.HostNetwork || pod.DNSPolicy != corev1.DNSClusterFirstWithHostNet || pod.ServiceAccountName != logship.Name {
		t.Errorf("host network %v, dns %s, account %s", pod.HostNetwork, pod.DNSPolicy, pod.ServiceAccountName)
	}
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Error("the pod automounts a token")
	}
	if len(pod.Tolerations) != 1 || pod.Tolerations[0].Operator != corev1.TolerationOpExists || pod.Tolerations[0].Key != "" {
		t.Errorf("tolerations %+v, want every taint tolerated", pod.Tolerations)
	}
	if pod.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Error("no RuntimeDefault seccomp profile")
	}
	if len(pod.Containers) != 1 || len(pod.InitContainers) != 1 {
		t.Fatalf("%d containers, %d init containers", len(pod.Containers), len(pod.InitContainers))
	}
	c, init := pod.Containers[0], pod.InitContainers[0]
	if c.Image != collectorImage || init.Image != busyboxImage {
		t.Errorf("images %s, %s", c.Image, init.Image)
	}
	for _, ctr := range []corev1.Container{c, init} {
		s := ctr.SecurityContext
		if *s.RunAsUser != 0 || !*s.ReadOnlyRootFilesystem || *s.AllowPrivilegeEscalation ||
			len(s.Capabilities.Drop) != 1 || s.Capabilities.Drop[0] != "ALL" || len(s.Capabilities.Add) != 0 {
			t.Errorf("%s: security context %+v", ctr.Name, s)
		}
	}
	if strings.Join(c.Args, " ") != "--config=/etc/log-collector/config.yaml" {
		t.Errorf("args %v", c.Args)
	}
	if c.LivenessProbe.HTTPGet.Port.IntValue() != logship.HealthPort || c.ReadinessProbe.HTTPGet.Port.IntValue() != logship.HealthPort {
		t.Error("the probes do not ask the health check")
	}
	if c.Resources.Limits.Memory().String() != "512Mi" {
		t.Errorf("memory limit %s", c.Resources.Limits.Memory())
	}
	env := map[string]corev1.EnvVar{}
	for _, e := range c.Env {
		env[e.Name] = e
	}
	if env["NODE_IP"].ValueFrom.FieldRef.FieldPath != "status.hostIP" || env["NODE_NAME"].ValueFrom.FieldRef.FieldPath != "spec.nodeName" {
		t.Errorf("env %+v", c.Env)
	}
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"} {
		if _, ok := env[name]; ok {
			t.Errorf("%s set without a proxy", name)
		}
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, m := range c.VolumeMounts {
		mounts[m.MountPath] = m
	}
	if m := mounts["/var/log/pods"]; !m.ReadOnly {
		t.Error("/var/log/pods is not mounted read-only")
	}
	if m := mounts["/etc/log-collector/config.yaml"]; !m.ReadOnly || m.SubPath != "config.yaml" {
		t.Errorf("config mount %+v", m)
	}
	if m := mounts["/etc/log-collector/secret"]; !m.ReadOnly {
		t.Errorf("secret mount %+v", m)
	}
	if _, ok := mounts[logship.HostDir]; !ok {
		t.Error("the data directory is not mounted")
	}
	volumes := map[string]corev1.Volume{}
	for _, v := range pod.Volumes {
		volumes[v.Name] = v
	}
	if hp := volumes["data"].HostPath; hp == nil || hp.Path != logship.HostDir || *hp.Type != corev1.HostPathDirectoryOrCreate {
		t.Errorf("data volume %+v", volumes["data"])
	}
	if hp := volumes["pods"].HostPath; hp == nil || hp.Path != "/var/log/pods" {
		t.Errorf("pods volume %+v", volumes["pods"])
	}
	if s := volumes["secret"].Secret; s == nil || s.SecretName != logship.Name {
		t.Errorf("secret volume %+v", volumes["secret"])
	}
	if cm := volumes["config"].ConfigMap; cm == nil || cm.Name != logship.Name {
		t.Errorf("config volume %+v", volumes["config"])
	}
	if r.daemonSet.Spec.Template.Annotations[logship.ChecksumAnnotation] == "" {
		t.Error("no checksum annotation")
	}
}

func TestPodTemplateCarriesTheRevisions(t *testing.T) {
	siem := destination("siem", v1alpha1.LogProtocolSyslog, "siem.example.com:6514")
	otel := destination("otel", v1alpha1.LogProtocolOTLPHTTP, "https://otel.example.com")
	in := inputs(siem, otel)
	in.Destinations[0].SecretVersion = "7"
	annotations := render(t, in).daemonSet.Spec.Template.Annotations
	for name, want := range map[string]string{
		"siem": logship.Revision(siem, "7"),
		"otel": logship.Revision(otel, ""),
	} {
		if got := annotations["appliance.otilm.com/log-destination-"+name]; got != want {
			t.Errorf("%s: revision annotation %q, want %q", name, got, want)
		}
	}
	if len(annotations) != 3 || annotations[logship.ChecksumAnnotation] == "" {
		t.Errorf("annotations %v, want the checksum and one revision per destination", annotations)
	}
	if got := logship.Revision(siem, "7"); got != logship.ExporterID(siem)+"@7" {
		t.Errorf("revision %s, want the exporter and the secret version", got)
	}
}

func TestQueueCleanupKeepsTheConfiguredExporters(t *testing.T) {
	siem := destination("siem", v1alpha1.LogProtocolSyslog, "siem.example.com:6514")
	otel := destination("otel", v1alpha1.LogProtocolOTLPHTTP, "https://otel.example.com")
	r := render(t, inputs(siem, otel))
	queue := func(d v1alpha1.LogDestination) string {
		return "exporter_" + strings.Replace(logship.ExporterID(d), "/", "_", 1) + "_logs"
	}
	init := r.daemonSet.Spec.Template.Spec.InitContainers[0]
	if len(init.Command) != 3 || init.Command[0] != "sh" || init.Command[1] != "-c" {
		t.Fatalf("command %v", init.Command)
	}
	script := init.Command[2]
	for _, want := range []string{
		"cd " + logship.HostDir + "/queue",
		"case \"$f\" in " + queue(siem) + "|" + queue(otel) + ") ;;",
		"rm -rf -- \"$f\"",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script %q lacks %q", script, want)
		}
	}
	if len(init.VolumeMounts) != 1 || init.VolumeMounts[0].MountPath != logship.HostDir {
		t.Errorf("init mounts %+v", init.VolumeMounts)
	}
}

func TestProxyEnvironment(t *testing.T) {
	in := inputs(destination("otel", v1alpha1.LogProtocolOTLPGRPC, "otel.example.com:4317"))
	in.Proxy = &v1alpha1.ProxySpec{HTTP: "http://proxy:3128", HTTPS: "http://proxy:3129", NoProxy: "ignored"}
	in.NoProxy = "localhost,.cluster.local,10.0.0.0/8"
	r := render(t, in)
	env := map[string]string{}
	for _, e := range r.daemonSet.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	want := map[string]string{"HTTP_PROXY": "http://proxy:3128", "HTTPS_PROXY": "http://proxy:3129", "NO_PROXY": in.NoProxy}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}
}

func TestPipelinePerDestination(t *testing.T) {
	siem := destination("siem", v1alpha1.LogProtocolSyslog, "siem.example.com:6514")
	otel := destination("otel", v1alpha1.LogProtocolOTLPGRPC, "otel.example.com:4317")
	r := render(t, inputs(siem, otel))
	for name, exporter := range map[string]string{"siem": logship.ExporterID(siem), "otel": logship.ExporterID(otel)} {
		p := r.at(t, "service", "pipelines", "logs/"+name).(map[string]any)
		if got := p["exporters"].([]any); len(got) != 1 || got[0] != exporter {
			t.Errorf("%s: exporters %v", name, got)
		}
		if got := p["receivers"].([]any); len(got) != 2 || got[0] != "file_log" || got[1] != "tcp_log" {
			t.Errorf("%s: receivers %v", name, got)
		}
		processors := p["processors"].([]any)
		if processors[0] != "memory_limiter" || !contains(processors, "filter/test-"+name) || !contains(processors, "transform/component") {
			t.Errorf("%s: processors %v", name, processors)
		}
		if i := index(processors, "transform/severity"); i < 0 || i < index(processors, "transform/component") {
			t.Errorf("%s: processors %v, want transform/severity after transform/component", name, processors)
		}
		if contains(processors, "filter/audit") {
			t.Errorf("%s: an everything pipeline filters audit", name)
		}
		if contains(processors, "transform/syslog") != (name == "siem") {
			t.Errorf("%s: processors %v", name, processors)
		}
	}
	test := r.at(t, "processors", "filter/test-siem", "logs", "log_record").([]any)
	if len(test) != 1 || test[0] != `attributes["appliance.test"] != nil and attributes["appliance.test"] != "siem"` {
		t.Errorf("test filter %v", test)
	}
}

func TestAuditPipeline(t *testing.T) {
	d := destination("audit", v1alpha1.LogProtocolOTLPHTTP, "https://otel.example.com")
	d.Content = v1alpha1.LogContentAudit
	r := render(t, inputs(d))
	processors := r.at(t, "service", "pipelines", "logs/audit", "processors").([]any)
	got := make([]string, len(processors))
	for i, p := range processors {
		got[i] = p.(string)
	}
	want := "memory_limiter,resource,transform/component,transform/severity,filter/test-audit,transform/audit-mark,filter/audit,transform/audit-unmark"
	if strings.Join(got, ",") != want {
		t.Errorf("processors %s, want %s", strings.Join(got, ","), want)
	}
	mark := strings.Join(toStrings(r.at(t, "processors", "transform/audit-mark", "log_statements")), "\n")
	for _, want := range []string{
		`["log.type"] == "audit" and resource.attributes["k8s.namespace.name"] == "appliance-system" and resource.attributes["k8s.container.name"] == "manager"`,
		`resource.attributes["k8s.namespace.name"] == "ilm" and log.cache["json"]["log"]["logger"] == "com.otilm.core.service.impl.AuditLogServiceImpl"`,
		`["log_record"]["audited"] == true`,
		`log.attributes["appliance.test"] != nil`,
	} {
		if !strings.Contains(mark, want) {
			t.Errorf("audit mark lacks %s", want)
		}
	}
	if strings.Contains(mark, `log.attributes["component"]`) {
		t.Error("the audit mark believes the derived component")
	}
}

// secretFile is the name of destination d's file of key in the collector's Secret: its exporter's name and the key.
func secretFile(d v1alpha1.LogDestination, key string) string {
	_, name, _ := strings.Cut(logship.ExporterID(d), "/")
	return name + "-" + key
}

func TestExporters(t *testing.T) {
	mtls := destination("siem", v1alpha1.LogProtocolSyslog, "[fd00::1]:6514")
	mtls.ClientCertificate = true
	bearer := destination("otel", v1alpha1.LogProtocolOTLPGRPC, "otel.example.com:4317")
	bearer.CA, bearer.Auth = v1alpha1.LogCACustom, v1alpha1.LogAuthBearer
	basic := destination("otel", v1alpha1.LogProtocolOTLPHTTP, "https://otel.example.com/a$b")
	basic.Auth = v1alpha1.LogAuthBasic
	tests := []struct {
		name        string
		dest        v1alpha1.LogDestination
		trustBundle bool
		want        map[string]any
		absent      []string
	}{
		{
			name: "syslog with the system roots",
			dest: destination("siem", v1alpha1.LogProtocolSyslog, "siem.example.com:6514"),
			want: map[string]any{"endpoint": "siem.example.com", "port": float64(6514), "network": "tcp", "protocol": "rfc5424",
				"enable_octet_counting": true, "tls.insecure": false},
			absent: []string{"tls.ca_file", "tls.cert_file", "headers"},
		},
		{
			name:        "syslog with the trust bundle and a client certificate",
			dest:        mtls,
			trustBundle: true,
			want: map[string]any{"endpoint": "fd00::1", "port": float64(6514), "tls.ca_file": secretDir + "trust-bundle.crt",
				"tls.include_system_ca_certs_pool": true, "tls.cert_file": secretDir + secretFile(mtls, "tls.crt"),
				"tls.key_file": secretDir + secretFile(mtls, "tls.key")},
		},
		{
			name:        "otlp/grpc with a custom CA and a bearer token",
			dest:        bearer,
			trustBundle: true,
			want: map[string]any{"endpoint": "otel.example.com:4317", "tls.ca_file": secretDir + secretFile(bearer, "ca.crt"),
				"headers.Authorization": "${file:" + secretDir + secretFile(bearer, "authorization") + "}"},
			absent: []string{"tls.include_system_ca_certs_pool", "network"},
		},
		{
			name: "otlp/http with basic authentication",
			dest: basic,
			want: map[string]any{"endpoint": "https://otel.example.com/a$$b",
				"headers.Authorization": "${file:" + secretDir + secretFile(basic, "authorization") + "}"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := inputs(tt.dest)
			if tt.trustBundle {
				in.TrustBundle = []byte("BUNDLE-PEM")
			}
			r := render(t, in)
			id := logship.ExporterID(tt.dest)
			for path, want := range tt.want {
				if got := r.at(t, append([]string{"exporters", id}, strings.Split(path, ".")...)...); got != want {
					t.Errorf("%s = %v, want %v", path, got, want)
				}
			}
			for _, path := range tt.absent {
				if r.has(append([]string{"exporters", id}, strings.Split(path, ".")...)...) {
					t.Errorf("%s is set", path)
				}
			}
			queue := r.at(t, "exporters", id, "sending_queue").(map[string]any)
			if queue["enabled"] != true || queue["storage"] != "file_storage/queue" || queue["sizer"] != "bytes" ||
				queue["queue_size"].(float64) >= logship.QueueBytes || queue["queue_size"].(float64) < logship.QueueBytes*0.9 {
				t.Errorf("sending queue %v", queue)
			}
			if _, ok := queue["batch"]; !ok {
				t.Error("the queue does not batch")
			}
			if r.at(t, "exporters", id, "retry_on_failure", "max_elapsed_time") != float64(0) {
				t.Error("retries are limited")
			}
		})
	}
}

func TestSecretFiles(t *testing.T) {
	mtls := destination("siem", v1alpha1.LogProtocolSyslog, "siem.example.com:6514")
	mtls.CA, mtls.ClientCertificate = v1alpha1.LogCACustom, true
	bearer := destination("bearer", v1alpha1.LogProtocolOTLPGRPC, "otel.example.com:4317")
	bearer.Auth = v1alpha1.LogAuthBearer
	basic := destination("basic", v1alpha1.LogProtocolOTLPHTTP, "https://otel.example.com")
	basic.Auth = v1alpha1.LogAuthBasic
	in := inputs(mtls, bearer)
	in.Destinations = append(in.Destinations, logship.Destination{LogDestination: basic, Secret: secrets})
	in.TrustBundle = []byte("BUNDLE-PEM")
	r := render(t, in)
	want := map[string]string{
		secretFile(mtls, "ca.crt"):          "CUSTOM-CA-PEM",
		secretFile(mtls, "tls.crt"):         "CLIENT-CERT-PEM",
		secretFile(mtls, "tls.key"):         "CLIENT-KEY-PEM",
		secretFile(bearer, "authorization"): "Bearer s3cr3t-t0ken$$x",
		secretFile(basic, "authorization"):  "Basic c2hpcHBlcjpwYTU1d29yZA==",
		"trust-bundle.crt":                  "BUNDLE-PEM",
	}
	if len(r.secret.Data) != len(want) {
		t.Errorf("secret files %v", keys(r.secret.Data))
	}
	for name, value := range want {
		if got := string(r.secret.Data[name]); got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
	config := r.configMap.Data["config.yaml"]
	for key, value := range secrets {
		if strings.Contains(config, string(value)) {
			t.Errorf("the config holds the secret %s", key)
		}
	}
	if strings.Contains(config, "c2hpcHBlcjpwYTU1d29yZA") || strings.Contains(config, "s3cr3t") {
		t.Error("the config holds a credential")
	}
}

func TestRenderRefuses(t *testing.T) {
	withoutKey := func(key string) map[string][]byte {
		s := map[string][]byte{}
		for k, v := range secrets {
			if k != key {
				s[k] = v
			}
		}
		return s
	}
	custom := destination("siem", v1alpha1.LogProtocolSyslog, "siem.example.com:6514")
	custom.CA = v1alpha1.LogCACustom
	mtls := destination("siem", v1alpha1.LogProtocolSyslog, "siem.example.com:6514")
	mtls.ClientCertificate = true
	bearer := destination("otel", v1alpha1.LogProtocolOTLPGRPC, "otel.example.com:4317")
	bearer.Auth = v1alpha1.LogAuthBearer
	basic := destination("otel", v1alpha1.LogProtocolOTLPHTTP, "https://otel.example.com")
	basic.Auth = v1alpha1.LogAuthBasic
	tests := map[string]logship.Inputs{
		"no destination": inputs(),
		"image without digest": func() logship.Inputs {
			in := inputs(destination("siem", v1alpha1.LogProtocolSyslog, "siem.example.com:6514"))
			in.Image = "otel/collector:latest"
			return in
		}(),
		"syslog endpoint without port": inputs(destination("siem", v1alpha1.LogProtocolSyslog, "siem.example.com")),
		"syslog endpoint bad port":     inputs(destination("siem", v1alpha1.LogProtocolSyslog, "siem.example.com:syslog")),
	}
	for name, tc := range map[string]struct {
		dest v1alpha1.LogDestination
		key  string
	}{
		"custom CA missing":   {custom, v1alpha1.LogSecretCA},
		"client cert missing": {mtls, v1alpha1.LogSecretCert},
		"client key missing":  {mtls, v1alpha1.LogSecretKey},
		"token missing":       {bearer, v1alpha1.LogSecretToken},
		"username missing":    {basic, v1alpha1.LogSecretUsername},
	} {
		in := inputs()
		in.Destinations = []logship.Destination{{LogDestination: tc.dest, Secret: withoutKey(tc.key)}}
		tests[name] = in
	}
	for name, in := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := logship.Render(in); err == nil {
				t.Error("rendered")
			}
		})
	}
}

func TestConfigShared(t *testing.T) {
	in := inputs(destination("siem", v1alpha1.LogProtocolSyslog, "siem.example.com:6514"))
	in.ApplianceName = "my${env:HOME}appliance"
	r := render(t, in)
	if got := r.at(t, "receivers", "file_log", "exclude").([]any); len(got) != 1 || got[0] != "/var/log/pods/appliance-logging_*/*/*.log" {
		t.Errorf("file_log excludes %v", got)
	}
	for path, want := range map[string]any{
		"receivers.file_log.start_at":             "end",
		"receivers.file_log.include_file_path":    true,
		"receivers.file_log.storage":              "file_storage/checkpoints",
		"receivers.tcp_log.listen_address":        "127.0.0.1:5170",
		"extensions.health_check.endpoint":        "${env:NODE_IP}:13133",
		"extensions.file_storage/queue.directory": logship.HostDir + "/queue",
		"service.telemetry.logs.encoding":         "json",
	} {
		if got := r.at(t, strings.Split(path, ".")...); got != want {
			t.Errorf("%s = %v, want %v", path, got, want)
		}
	}
	prometheus := r.at(t, "service", "telemetry", "metrics", "readers").([]any)[0].(map[string]any)["pull"].(map[string]any)["exporter"].(map[string]any)["prometheus"].(map[string]any)
	if prometheus["host"] != "${env:NODE_IP}" || prometheus["port"] != float64(logship.MetricsPort) {
		t.Errorf("prometheus %v", prometheus)
	}
	attrs := map[string]any{}
	for _, a := range r.at(t, "processors", "resource", "attributes").([]any) {
		m := a.(map[string]any)
		attrs[m["key"].(string)] = m["value"]
	}
	if attrs["appliance.name"] != "my$${env:HOME}appliance" || attrs["appliance.version"] != "0.1.0" || attrs["host.name"] != "${env:NODE_NAME}" {
		t.Errorf("resource attributes %v", attrs)
	}
	component := strings.Join(toStrings(r.at(t, "processors", "transform/component", "log_statements")), "\n")
	for _, want := range []string{`"postgresql"`, `"traefik"`, `"appliance-manager"`, `"kernel"`, `log.attributes["talos-service"]`} {
		if !strings.Contains(component, want) {
			t.Errorf("component statements lack %s", want)
		}
	}
	severity := toStrings(r.at(t, "processors", "transform/severity", "log_statements"))
	if len(severity) != 4 || r.at(t, "processors", "transform/severity", "error_mode") != "ignore" {
		t.Errorf("severity processor %v", r.at(t, "processors", "transform/severity"))
	}
	for i, want := range []string{
		`SEVERITY_NUMBER_ERROR) where log.severity_number == SEVERITY_NUMBER_UNSPECIFIED and IsMatch(log.body, "(?i)\"level\"\\s*:\\s*\"(error|err|fatal|panic|critical)\"")`,
		`SEVERITY_NUMBER_WARN) where log.severity_number == SEVERITY_NUMBER_UNSPECIFIED and IsMatch(log.body, "(?i)\"level\"\\s*:\\s*\"(warn|warning)\"")`,
		`SEVERITY_NUMBER_INFO) where log.severity_number == SEVERITY_NUMBER_UNSPECIFIED and IsMatch(log.body, "(?i)\"level\"\\s*:\\s*\"(info|notice)\"")`,
		`SEVERITY_NUMBER_DEBUG) where log.severity_number == SEVERITY_NUMBER_UNSPECIFIED and IsMatch(log.body, "(?i)\"level\"\\s*:\\s*\"(debug|trace)\"")`,
	} {
		if i >= len(severity) || !strings.HasPrefix(severity[i], "set(log.severity_number, ") || !strings.HasSuffix(severity[i], want) {
			t.Errorf("severity statement %d %q, want it to end with %s", i, severity[i:min(i+1, len(severity))], want)
		}
	}
	if raw := r.configMap.Data["config.yaml"]; strings.Count(raw, "transform/severity") < 2 {
		t.Errorf("rendered config names transform/severity %d times, want the processor and the pipeline", strings.Count(raw, "transform/severity"))
	}
	syslog := strings.Join(toStrings(r.at(t, "processors", "transform/syslog", "log_statements")), "\n")
	for _, want := range []string{`set(log.attributes["message"], log.body)`, `log.attributes["appname"]`, `log.attributes["hostname"]`} {
		if !strings.Contains(syslog, want) {
			t.Errorf("syslog statements lack %s", want)
		}
	}
}

func TestRenderIsDeterministic(t *testing.T) {
	in := inputs(
		destination("siem", v1alpha1.LogProtocolSyslog, "siem.example.com:6514"),
		destination("otel", v1alpha1.LogProtocolOTLPHTTP, "https://otel.example.com"),
	)
	in.TrustBundle = []byte("BUNDLE")
	first := render(t, in)
	for range 5 {
		again := render(t, in)
		if again.configMap.Data["config.yaml"] != first.configMap.Data["config.yaml"] ||
			again.daemonSet.Spec.Template.Annotations[logship.ChecksumAnnotation] != first.daemonSet.Spec.Template.Annotations[logship.ChecksumAnnotation] {
			t.Fatal("two renders differ")
		}
	}
}

func TestChecksumFollowsConfigAndSecret(t *testing.T) {
	sum := func(in logship.Inputs) string {
		return render(t, in).daemonSet.Spec.Template.Annotations[logship.ChecksumAnnotation]
	}
	d := destination("otel", v1alpha1.LogProtocolOTLPGRPC, "otel.example.com:4317")
	d.Auth = v1alpha1.LogAuthBearer
	with := func(change func(*logship.Inputs)) logship.Inputs {
		in := inputs(d)
		in.Destinations[0].SecretVersion = "1"
		in.TrustBundle = []byte("BUNDLE-PEM")
		change(&in)
		return in
	}
	base := sum(with(func(*logship.Inputs) {}))
	for name, tc := range map[string]struct {
		change func(*logship.Inputs)
		rolls  bool
	}{
		"secret version": {func(in *logship.Inputs) { in.Destinations[0].SecretVersion = "2" }, true},
		"trust bundle":   {func(in *logship.Inputs) { in.TrustBundle = []byte("OTHER-BUNDLE-PEM") }, true},
		"config":         {func(in *logship.Inputs) { in.Version = "0.2.0" }, true},
		"secret files alone": {func(in *logship.Inputs) {
			in.Destinations[0].Secret = map[string][]byte{v1alpha1.LogSecretToken: []byte("another")}
		}, false},
	} {
		if got := sum(with(tc.change)); (got != base) != tc.rolls {
			t.Errorf("%s: checksum changed %v, want %v", name, got != base, tc.rolls)
		}
	}
}

func TestExporterID(t *testing.T) {
	for protocol, kind := range map[string]string{
		v1alpha1.LogProtocolSyslog:   "syslog/",
		v1alpha1.LogProtocolOTLPGRPC: "otlp_grpc/",
		v1alpha1.LogProtocolOTLPHTTP: "otlp_http/",
	} {
		got := logship.ExporterID(v1alpha1.LogDestination{Name: "x", Protocol: protocol, Endpoint: "e:1"})
		if !regexp.MustCompile(`^` + kind + `x-[0-9a-f]{8}$`).MatchString(got) {
			t.Errorf("%s: %s, want %sx-<8 hex>", protocol, got, kind)
		}
	}
	base := destination("x", v1alpha1.LogProtocolSyslog, "siem.example.com:6514")
	id := logship.ExporterID(base)
	suffix := id[strings.LastIndex(id, "-"):]
	changed := func(change func(*v1alpha1.LogDestination)) string {
		d := base
		change(&d)
		return logship.ExporterID(d)
	}
	if got := changed(func(d *v1alpha1.LogDestination) { d.Endpoint = "other.example.com:6514" }); got == id {
		t.Error("a changed endpoint keeps the ID")
	}
	if got := changed(func(d *v1alpha1.LogDestination) { d.Content = v1alpha1.LogContentAudit }); got == id {
		t.Error("a changed content keeps the ID")
	}
	grpc := destination("x", v1alpha1.LogProtocolOTLPGRPC, "otel.example.com:4318")
	http := grpc
	http.Protocol = v1alpha1.LogProtocolOTLPHTTP
	grpcID, httpID := logship.ExporterID(grpc), logship.ExporterID(http)
	if grpcID[strings.LastIndex(grpcID, "-"):] == httpID[strings.LastIndex(httpID, "-"):] {
		t.Errorf("a changed protocol keeps the hash: %s, %s", grpcID, httpID)
	}
	if got := changed(func(d *v1alpha1.LogDestination) { d.Content = "" }); got != id {
		t.Errorf("an empty content %s, want the ID of everything %s", got, id)
	}
	if got := changed(func(d *v1alpha1.LogDestination) { d.Name = "y" }); got != "syslog/y"+suffix {
		t.Errorf("a renamed destination %s, want syslog/y%s", got, suffix)
	}
}

func TestTestRecord(t *testing.T) {
	line := logship.TestRecord("siem")
	if !bytes.HasSuffix(line, []byte("\n")) || bytes.Count(line, []byte("\n")) != 1 {
		t.Fatalf("%q is not one line", line)
	}
	var record map[string]string
	if err := json.Unmarshal(line, &record); err != nil {
		t.Fatal(err)
	}
	if record["appliance.test"] != "siem" || !strings.Contains(record["msg"], "siem") || record["talos-level"] != "info" || record["talos-time"] == "" {
		t.Errorf("record %v", record)
	}
}

func index(list []any, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	return -1
}

func contains(list []any, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func toStrings(v any) []string {
	var out []string
	for _, s := range v.([]any) {
		out = append(out, s.(string))
	}
	return out
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
