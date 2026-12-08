package talos

import (
	"context"
	"errors"
	"fmt"

	"github.com/siderolabs/talos/pkg/machinery/constants"
)

// dataMount is where Talos mounts the user volume "data".
const dataMount = "/var/mnt/data"

// dataVolumeName is the name of the user volume that holds the appliance's data.
const dataVolumeName = "data"

// dataVolumeID is the ID of the user volume "data", by which a reset wipes it.
const dataVolumeID = constants.UserVolumePrefix + dataVolumeName

// DataVolume returns the size and free space of the node's data volume.
func (n *node) DataVolume(ctx context.Context) (size, free uint64, err error) {
	resp, err := n.c.Mounts(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("list the mounts: %w", err)
	}
	for _, msg := range resp.GetMessages() {
		for _, m := range msg.GetStats() {
			if m.GetMountedOn() == dataMount {
				return m.GetSize(), m.GetAvailable(), nil
			}
		}
	}
	return 0, 0, errors.New("the node reports no data volume")
}
