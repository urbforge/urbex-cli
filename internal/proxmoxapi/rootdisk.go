package proxmoxapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// RootDiskGB is the size of an LXC's root disk, or of a VM's (its scsi0),
// in GiB, rounded up; 0 if its configuration doesn't say.
func (c *Client) RootDiskGB(ctx context.Context, node string, vmid int, vm bool) (int, error) {
	kind, key := "lxc", "rootfs"
	if vm {
		kind, key = "qemu", "scsi0"
	}
	data, err := c.call(ctx, http.MethodGet, fmt.Sprintf("/nodes/%s/%s/%d/config", node, kind, vmid), nil)
	if err != nil {
		return 0, err
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		return 0, err
	}
	value, _ := cfg[key].(string)
	return ParseMountPoint(key, value).SizeGB, nil
}
