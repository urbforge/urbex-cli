package proxmoxapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRootDiskGB(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nodes/pve/lxc/9100/config":
			w.Write([]byte(`{"data":{"rootfs":"local-zfs:subvol-9100-disk-0,size=15G","mp0":"local-zfs:subvol-9100-disk-1,mp=/srv,size=99G","memory":1024}}`))
		case "/nodes/pve/lxc/9102/config":
			w.Write([]byte(`{"data":{"rootfs":"local:9102/vm.raw,size=10752M"}}`))
		case "/nodes/pve/qemu/9101/config":
			w.Write([]byte(`{"data":{"scsi0":"local-zfs:base-9080-disk-0/vm-9101-disk-0,discard=on,iothread=1,size=20G","scsi1":"local-zfs:vm-9101-disk-1,size=3G"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "t", false)
	for _, want := range []struct {
		vmid int
		vm   bool
		gb   int
	}{{9100, false, 15}, {9102, false, 11}, {9101, true, 20}} {
		if got, err := c.RootDiskGB(context.Background(), "pve", want.vmid, want.vm); err != nil || got != want.gb {
			t.Errorf("RootDiskGB(%d) = %d, %v, want %d", want.vmid, got, err, want.gb)
		}
	}
	if _, err := c.RootDiskGB(context.Background(), "pve", 9999, false); err == nil {
		t.Error("a machine that isn't there is an error")
	}
}
