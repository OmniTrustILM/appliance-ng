package talos

import "testing"

const gb = 1000 * 1000 * 1000

func TestDataDisk(t *testing.T) {
	system := Disk{ID: "sys", DevPath: "/dev/vda", SizeBytes: 50 * gb, System: true}
	small := Disk{ID: "small", DevPath: "/dev/vdb", SizeBytes: 19 * gb, Empty: true}
	exact := Disk{ID: "exact", DevPath: "/dev/vdc", SizeBytes: 20 * gb, Empty: true}
	large := Disk{ID: "large", DevPath: "/dev/vdd", SizeBytes: 100 * gb, Empty: true}
	used := Disk{ID: "used", DevPath: "/dev/vde", SizeBytes: 500 * gb}
	noID := Disk{DevPath: "/dev/vdf", SizeBytes: 500 * gb, Empty: true}
	emptySystem := Disk{ID: "sys2", DevPath: "/dev/vdg", SizeBytes: 500 * gb, System: true, Empty: true}

	usb := Disk{ID: "usb", DevPath: "/dev/sdb", SizeBytes: 500 * gb, Empty: true, USB: true}
	shared := Disk{ID: "same", DevPath: "/dev/vdh", SizeBytes: 500 * gb, Empty: true, SharedID: true}
	// Before the install, the disk the installer will take is marked System and is as empty as the others.
	installTarget := Disk{ID: "target", DevPath: "/dev/vda", SizeBytes: 500 * gb, System: true, Empty: true, Probed: true}

	tests := []struct {
		name  string
		disks []Disk
		want  string
	}{
		{"none", nil, ""},
		{"system only", []Disk{system}, ""},
		{"one small", []Disk{system, small}, ""},
		{"exactly the minimum", []Disk{system, exact}, "exact"},
		{"two empty, the largest", []Disk{system, exact, large}, "large"},
		{"in use", []Disk{system, used}, ""},
		{"usb", []Disk{system, usb}, ""},
		{"without an ID", []Disk{system, noID}, ""},
		{"system disk is never chosen", []Disk{emptySystem}, ""},
		{"largest eligible", []Disk{system, noID, used, small, exact}, "exact"},
		{"ID shared with another disk", []Disk{system, shared, exact}, "exact"},
		{"never the install target", []Disk{installTarget, large}, "large"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := DataDisk(tt.disks)
			if ok != (tt.want != "") || got.ID != tt.want {
				t.Errorf("got %q, %v; want %q", got.ID, ok, tt.want)
			}
		})
	}
}
