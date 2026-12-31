package hostmetrics

import (
	"reflect"
	"syscall"
	"testing"

	"github.com/aiguy110/tandem/internal/store"
)

func TestSampleDisks(t *testing.T) {
	const home, legacy = "/home/test", "/data/tandem"
	rootFS := syscall.Statfs_t{Fsid: syscall.Fsid{X__val: [2]int32{1}}, Blocks: 100, Bavail: 70, Bsize: 2}
	homeFS := syscall.Statfs_t{Fsid: syscall.Fsid{X__val: [2]int32{2}}, Blocks: 300, Bavail: 100, Bsize: 2}
	legacyFS := syscall.Statfs_t{Fsid: syscall.Fsid{X__val: [2]int32{3}}, Blocks: 40, Bavail: 30, Bsize: 2}
	rootDisk := store.HostDisk{ID: "root", Used: 60, Total: 200}
	homeDisk := store.HostDisk{ID: "home", Used: 400, Total: 600}
	for _, tc := range []struct {
		name string
		fs   map[string]syscall.Statfs_t
		want []store.HostDisk
	}{
		{"separate filesystems", map[string]syscall.Statfs_t{"/": rootFS, home: homeFS, legacy: legacyFS}, []store.HostDisk{rootDisk, homeDisk}},
		{"shared filesystem", map[string]syscall.Statfs_t{"/": rootFS, home: rootFS, legacy: legacyFS}, []store.HostDisk{rootDisk}},
		{"root unavailable", map[string]syscall.Statfs_t{home: homeFS, legacy: legacyFS}, []store.HostDisk{homeDisk}},
		{"home unavailable", map[string]syscall.Statfs_t{"/": rootFS, legacy: legacyFS}, []store.HostDisk{rootDisk}},
		{"legacy unavailable", map[string]syscall.Statfs_t{"/": rootFS, home: homeFS}, []store.HostDisk{rootDisk, homeDisk}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m store.HostMetric
			sampleDisks(&m, home, legacy, func(path string, stat *syscall.Statfs_t) error {
				fs, ok := tc.fs[path]
				if !ok {
					return syscall.ENOENT
				}
				*stat = fs
				return nil
			})
			if !reflect.DeepEqual(m.Disks, tc.want) {
				t.Fatalf("disks = %+v, want %+v", m.Disks, tc.want)
			}
			if _, ok := tc.fs[legacy]; ok {
				if m.DiskUsed != 20 || m.DiskTotal != 80 {
					t.Fatalf("legacy disk = %d / %d, want 20 / 80", m.DiskUsed, m.DiskTotal)
				}
			} else if m.DiskUsed != 0 || m.DiskTotal != 0 {
				t.Fatalf("unavailable legacy disk = %d / %d", m.DiskUsed, m.DiskTotal)
			}
		})
	}
}
