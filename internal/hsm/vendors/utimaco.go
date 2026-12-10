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
	var devices []endpoint
	clusters, inCluster, clusterDevices, clusterLine := 0, false, 0, 0
	closeCluster := func() error {
		if inCluster && clusterDevices == 0 {
			return fileError(utimacoConfig, "the [HSMCluster] block at line %d has no Devices", clusterLine)
		}
		return nil
	}
	scanner := bufio.NewScanner(bytes.NewReader(files[utimacoConfig]))
	// A line may be as long as the files may be.
	scanner.Buffer(nil, MaxFilesSize+1)
	for n := 1; scanner.Scan(); n++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if err := closeCluster(); err != nil {
				return nil, err
			}
			inCluster = strings.EqualFold(line, "[HSMCluster]")
			if inCluster {
				clusters, clusterDevices, clusterLine = clusters+1, 0, n
			}
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !inCluster || !ok || !strings.EqualFold(strings.TrimSpace(key), "Devices") {
			continue
		}
		for _, device := range strings.FieldsFunc(value, func(r rune) bool { return r == ' ' || r == '\t' || r == ',' }) {
			port, host, ok := strings.Cut(device, "@")
			if !ok || !portRegexp.MatchString(port) || !hostRegexp.MatchString(host) {
				return nil, fileError(utimacoConfig, "line %d: each device must be <port>@<host>", n)
			}
			if len(devices) == maxUtimacoDevices {
				return nil, fileError(utimacoConfig, "lists more than %d devices", maxUtimacoDevices)
			}
			clusterDevices++
			devices = append(devices, endpoint{address: net.JoinHostPort(host, port),
				label: fmt.Sprintf("device %d of cluster %d in %s", clusterDevices, clusters, utimacoConfig)})
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fileError(utimacoConfig, "cannot be read as text")
	}
	if err := closeCluster(); err != nil {
		return nil, err
	}
	if clusters == 0 {
		return nil, fileError(utimacoConfig, "has no [HSMCluster] block")
	}
	return devices, nil
}
