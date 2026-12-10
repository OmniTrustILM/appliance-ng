package vendors

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"strings"

	v1alpha1 "github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

const utimacoConfig = "cs_pkcs11_R3.cfg"

// maxUtimacoDevices bounds the devices a configuration lists, each of which the pre-flight dials.
const maxUtimacoDevices = 16

// utimaco is the Utimaco CryptoServer: its devices are listed in the uploaded R3 library configuration.
var utimaco = Vendor{
	Name: v1alpha1.HsmVendorUtimaco,
	Files: []FileSpec{{Name: utimacoConfig, Required: true,
		Description: "The PKCS#11 R3 library configuration: one [HSMCluster] block per slot, with Devices = <port>@<host>."}},
	ModulePath:    ModulePath,
	ImageRequired: true,
	Arch:          "amd64",
	endpoints:     utimacoDevices,
}

// utimacoDevices returns every device of every [HSMCluster] block of the configuration, named by its place in it,
// which must have at least one block, each with at least one device, and at most maxUtimacoDevices in all.
func utimacoDevices(files map[string][]byte, _ map[string]string) ([]endpoint, error) {
	var p utimacoParser
	scanner := bufio.NewScanner(bytes.NewReader(files[utimacoConfig]))
	// A line may be as long as the files may be.
	scanner.Buffer(nil, MaxFilesSize+1)
	for n := 1; scanner.Scan(); n++ {
		if err := p.line(n, strings.TrimSpace(scanner.Text())); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fileError(utimacoConfig, "cannot be read as text")
	}
	if err := p.closeCluster(); err != nil {
		return nil, err
	}
	if p.clusters == 0 {
		return nil, fileError(utimacoConfig, "has no [HSMCluster] block")
	}
	return p.devices, nil
}

// utimacoParser holds the state of a pass over the lines of an R3 library configuration.
type utimacoParser struct {
	devices        []endpoint
	clusters       int
	inCluster      bool
	clusterDevices int
	clusterLine    int
}

// line takes one trimmed line: a section header, a Devices entry of an [HSMCluster] block, or anything else.
func (p *utimacoParser) line(n int, line string) error {
	if line == "" || line[0] == '#' || line[0] == ';' {
		return nil
	}
	if strings.HasPrefix(line, "[") {
		return p.section(n, line)
	}
	key, value, ok := strings.Cut(line, "=")
	if !p.inCluster || !ok || !strings.EqualFold(strings.TrimSpace(key), "Devices") {
		return nil
	}
	for _, device := range strings.FieldsFunc(value, func(r rune) bool { return r == ' ' || r == '\t' || r == ',' }) {
		if err := p.device(n, device); err != nil {
			return err
		}
	}
	return nil
}

// section closes the current block and opens the next one, counting it when it is an [HSMCluster].
func (p *utimacoParser) section(n int, line string) error {
	if err := p.closeCluster(); err != nil {
		return err
	}
	p.inCluster = strings.EqualFold(line, "[HSMCluster]")
	if p.inCluster {
		p.clusters, p.clusterDevices, p.clusterLine = p.clusters+1, 0, n
	}
	return nil
}

// device adds one <port>@<host> device of the current cluster.
func (p *utimacoParser) device(n int, device string) error {
	port, host, ok := strings.Cut(device, "@")
	if !ok || !portRegexp.MatchString(port) || !hostRegexp.MatchString(host) {
		return fileError(utimacoConfig, "line %d: each device must be <port>@<host>", n)
	}
	if len(p.devices) == maxUtimacoDevices {
		return fileError(utimacoConfig, "lists more than %d devices", maxUtimacoDevices)
	}
	p.clusterDevices++
	p.devices = append(p.devices, endpoint{address: net.JoinHostPort(host, port),
		label: fmt.Sprintf("device %d of cluster %d in %s", p.clusterDevices, p.clusters, utimacoConfig)})
	return nil
}

// closeCluster refuses an [HSMCluster] block that ends without a device.
func (p *utimacoParser) closeCluster() error {
	if p.inCluster && p.clusterDevices == 0 {
		return fileError(utimacoConfig, "the [HSMCluster] block at line %d has no Devices", p.clusterLine)
	}
	return nil
}
