package talos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/siderolabs/talos/pkg/machinery/api/common"
	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/types/runtime/extensions"
	"go.yaml.in/yaml/v4"
)

// Diagnostics reads what a support bundle holds of a Talos node. It reads only; the machine configuration comes
// back with its secrets replaced.
type Diagnostics interface {
	// ServiceLogs returns the newest maxBytes of the log of the system service service.
	ServiceLogs(ctx context.Context, service string, maxBytes int) ([]byte, error)
	// KernelLog returns the newest maxBytes of the kernel log.
	KernelLog(ctx context.Context, maxBytes int) ([]byte, error)
	// ResourcesYAML returns every resource of type typ in namespace ns as YAML documents.
	ResourcesYAML(ctx context.Context, ns, typ string) ([]byte, error)
	// RedactedConfig returns the running machine configuration with its secrets replaced (machinery RedactSecrets), and
	// the file contents and environment values of every extension service configuration as well.
	RedactedConfig(ctx context.Context) ([]byte, error)
}

// secretReplacement stands in for every secret of the machine configuration.
const secretReplacement = "REDACTED"

// systemNamespace is the containerd namespace of the system services.
const systemNamespace = "system"

func (n *node) ServiceLogs(ctx context.Context, service string, maxBytes int) ([]byte, error) {
	stream, err := n.c.Logs(ctx, systemNamespace, common.ContainerDriver_CONTAINERD, service, false, -1)
	if err != nil {
		return nil, fmt.Errorf("read the log of %s: %w", service, err)
	}
	data, err := readTail(stream, maxBytes)
	if err != nil {
		return nil, fmt.Errorf("read the log of %s: %w", service, err)
	}
	return data, nil
}

func (n *node) KernelLog(ctx context.Context, maxBytes int) ([]byte, error) {
	stream, err := n.c.Dmesg(ctx, false, false)
	if err != nil {
		return nil, fmt.Errorf("read the kernel log: %w", err)
	}
	data, err := readTail(stream, maxBytes)
	if err != nil {
		return nil, fmt.Errorf("read the kernel log: %w", err)
	}
	return data, nil
}

// dataStream is a server stream of data chunks.
type dataStream interface {
	Recv() (*common.Data, error)
}

// readTail reads the stream to its end and returns the last limit bytes of it.
func readTail(s dataStream, limit int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := s.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		buf = append(buf, chunk.GetBytes()...)
		if len(buf) >= 2*limit {
			buf = append(buf[:0], buf[len(buf)-limit:]...)
		}
	}
	if len(buf) > limit {
		buf = buf[len(buf)-limit:]
	}
	return buf, nil
}

func (n *node) ResourcesYAML(ctx context.Context, ns, typ string) ([]byte, error) {
	list, err := n.st.List(ctx, resource.NewMetadata(ns, typ, "", resource.VersionUndefined))
	if err != nil {
		return nil, fmt.Errorf("list %s/%s: %w", ns, typ, err)
	}
	var out bytes.Buffer
	for _, r := range list.Items {
		doc, err := resource.MarshalYAML(r)
		if err == nil {
			var body []byte
			if body, err = yaml.Marshal(doc); err == nil {
				out.WriteString("---\n")
				out.Write(body)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("encode %s: %w", resource.String(r), err)
		}
	}
	return out.Bytes(), nil
}

func (n *node) RedactedConfig(ctx context.Context) ([]byte, error) {
	cfg, err := n.machineConfig(ctx)
	if err != nil {
		return nil, err
	}
	docs := cfg.RedactSecrets(secretReplacement).Documents()
	for i, doc := range docs {
		if ext, ok := doc.(*extensions.ServiceConfigV1Alpha1); ok {
			docs[i] = redactExtension(ext)
		}
	}
	redacted, err := container.New(docs...)
	if err != nil {
		return nil, fmt.Errorf("rebuild machine configuration: %w", err)
	}
	data, err := redacted.EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
	if err != nil {
		return nil, fmt.Errorf("encode machine configuration: %w", err)
	}
	return data, nil
}

// redactExtension returns a copy of ext with the content of its files and the values of its environment replaced:
// RedactSecrets keeps them, and the first boot passes the setup's secrets in them.
func redactExtension(ext *extensions.ServiceConfigV1Alpha1) configdoc.Document {
	out := ext.DeepCopy()
	for i := range out.ServiceConfigFiles {
		out.ServiceConfigFiles[i].ConfigFileContent = secretReplacement
	}
	for i, env := range out.ServiceEnvironment {
		name, _, _ := strings.Cut(env, "=")
		out.ServiceEnvironment[i] = name + "=" + secretReplacement
	}
	return out
}
