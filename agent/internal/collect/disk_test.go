package collect

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// multiDiskHost builds a host tree with the system disk (sda, LVM root), a
// USB data disk (sdb1 on /srv/data) and an LVM data volume (dm-1 on /srv/lv).
type multiDiskHost struct {
	t    *testing.T
	fs   HostFS
	devs map[string]uint64 // mount path under fs.Root -> st_dev
}

func newMultiDiskHost(t *testing.T) *multiDiskHost {
	base := t.TempDir()
	h := &multiDiskHost{t: t, fs: HostFS{
		Proc: filepath.Join(base, "proc"), Sys: filepath.Join(base, "sys"), Root: filepath.Join(base, "root"),
	}}
	for _, dir := range []string{"sda/device", "sdb/device", "loop0", "dm-0/dm", "dm-1/dm"} {
		h.mkdir(filepath.Join(h.fs.Sys, "block", dir))
	}
	h.write(filepath.Join(h.fs.Sys, "block/dm-0/dm/name"), "ubuntu--vg-ubuntu--lv\n")
	h.write(filepath.Join(h.fs.Sys, "block/dm-1/dm/name"), "vg-data\n")
	h.devs = map[string]uint64{
		h.fs.Root:                     1,
		h.fs.root("/srv/data"):        2,
		h.fs.root("/srv/data/backup"): 2, // bind mount of the same disk
		h.fs.root("/srv/lv"):          3,
		h.fs.root("/mnt/usb stick"):   1, // mounted on the host, not propagated
	}
	return h
}

func (h *multiDiskHost) mkdir(p string) {
	if err := os.MkdirAll(p, 0o755); err != nil {
		h.t.Fatal(err)
	}
}

func (h *multiDiskHost) write(p, content string) {
	h.mkdir(filepath.Dir(p))
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *multiDiskHost) mounts(lines ...string) {
	h.write(filepath.Join(h.fs.Proc, "1", "mounts"), strings.Join(lines, "\n")+"\n")
}

// diskstats writes sectors read/written per device.
func (h *multiDiskHost) diskstats(sectors map[string][2]uint64) {
	var b strings.Builder
	for name, rw := range sectors {
		fmt.Fprintf(&b, "   8       0 %s 10 0 %d 0 20 0 %d 0 0 0 0 0 0 0 0 0 0\n", name, rw[0], rw[1])
	}
	h.write(filepath.Join(h.fs.Proc, "diskstats"), b.String())
}

func (h *multiDiskHost) sampler() *diskSampler {
	return &diskSampler{
		devID: func(p string) (uint64, error) {
			if id, ok := h.devs[p]; ok {
				return id, nil
			}
			return 0, errors.New("no such mount")
		},
		statFS: func(p string) (fsStat, error) {
			switch p {
			case h.fs.Root:
				return fsStat{total: 100 << 30, free: 50 << 30, avail: 45 << 30}, nil
			case h.fs.root("/srv/data"):
				return fsStat{total: 1000 << 30, free: 900 << 30, avail: 850 << 30}, nil
			case h.fs.root("/srv/lv"):
				return fsStat{total: 200 << 30, free: 200 << 30, avail: 200 << 30}, nil
			}
			return fsStat{}, errors.New("statfs failed")
		},
	}
}

var hostMountTable = []string{
	"/dev/mapper/ubuntu--vg-ubuntu--lv / ext4 rw,relatime 0 0",
	"proc /proc proc rw,nosuid,nodev,noexec,relatime 0 0",
	"tmpfs /run tmpfs rw,nosuid,nodev 0 0",
	"/dev/sda2 /boot ext4 rw,relatime 0 0",
	"/dev/sda1 /boot/efi vfat rw,relatime 0 0",
	"/dev/loop0 /snap/core22/2045 squashfs ro,nodev,relatime 0 0",
	"overlay /var/lib/docker/overlay2/abc/merged overlay rw,relatime 0 0",
	"/dev/sdb1 /srv/data ext4 rw,relatime 0 0",
	"/dev/sdb1 /srv/data/backup ext4 rw,relatime 0 0",
	`/dev/sdc1 /mnt/usb\040stick exfat rw,relatime 0 0`,
	"/dev/mapper/vg-data /srv/lv xfs rw,relatime 0 0",
}

func TestDisksListsEveryMountedDisk(t *testing.T) {
	h := newMultiDiskHost(t)
	h.mounts(hostMountTable...)
	h.diskstats(map[string][2]uint64{"sda": {1000, 2000}, "sdb": {0, 0}, "sdb1": {0, 0}, "dm-1": {0, 0}, "loop0": {500, 0}})
	s := h.sampler()
	t0 := time.Unix(1000, 0)

	first := s.Sample(h.fs, t0)
	var mounts []string
	for _, d := range first {
		mounts = append(mounts, d.Mount+"="+d.Device)
	}
	if got, want := strings.Join(mounts, " "), "/=ubuntu--vg-ubuntu--lv /srv/data=sdb1 /srv/lv=vg-data"; got != want {
		t.Fatalf("disks = %s, want %s", got, want)
	}
	if d := first[1]; d.Total != 1000<<30 || d.Free != 850<<30 || d.Used != 100<<30 {
		t.Errorf("data disk = %+v", d)
	}
	if first[0].ReadBps != 0 || first[1].WriteBps != 0 {
		t.Error("first sample must not report a rate")
	}

	// Two seconds later: 4096 sectors read on sda and 2048 written on the USB disk.
	h.diskstats(map[string][2]uint64{"sda": {5096, 2000}, "sdb": {0, 2048}, "sdb1": {0, 2048}, "dm-1": {0, 0}, "loop0": {9000, 0}})
	second := s.Sample(h.fs, t0.Add(2*time.Second))
	if r, w := second[0].ReadBps, second[0].WriteBps; r != 4096*512/2 || w != 2048*512/2 {
		t.Errorf("root (machine-wide) rates = %d/%d", r, w)
	}
	if r, w := second[1].ReadBps, second[1].WriteBps; r != 0 || w != 2048*512/2 {
		t.Errorf("/srv/data rates = %d/%d", r, w)
	}
	if second[2].ReadBps != 0 || second[2].WriteBps != 0 {
		t.Errorf("/srv/lv rates = %+v", second[2])
	}
}

func TestDisksFollowMountsWithoutRestart(t *testing.T) {
	h := newMultiDiskHost(t)
	h.mounts(hostMountTable[:7]...) // only the system disk
	h.diskstats(map[string][2]uint64{"sda": {1000, 1000}})
	s := h.sampler()
	t0 := time.Unix(1000, 0)
	if got := s.Sample(h.fs, t0); len(got) != 1 || got[0].Mount != "/" {
		t.Fatalf("before mount = %+v", got)
	}

	// The USB disk gets mounted; its counters are already large, which must
	// not show up as a spike on the first sample that sees it.
	h.mounts(append(hostMountTable[:7:7], "/dev/sdb1 /srv/data ext4 rw,relatime 0 0")...)
	h.diskstats(map[string][2]uint64{"sda": {1000, 1000}, "sdb": {1 << 30, 1 << 30}, "sdb1": {1 << 30, 1 << 30}})
	got := s.Sample(h.fs, t0.Add(time.Second))
	if len(got) != 2 || got[1].Mount != "/srv/data" {
		t.Fatalf("after mount = %+v", got)
	}
	if got[0].ReadBps != 0 || got[1].ReadBps != 0 {
		t.Errorf("new disk must not spike: %+v", got)
	}

	h.mounts(hostMountTable[:7]...)
	if got := s.Sample(h.fs, t0.Add(2*time.Second)); len(got) != 1 {
		t.Errorf("after unmount = %+v", got)
	}
}

func TestDisksSkipsAMountThatFailsToStat(t *testing.T) {
	h := newMultiDiskHost(t)
	h.mounts(hostMountTable...)
	h.diskstats(nil)
	s := h.sampler()
	delete(h.devs, h.fs.root("/srv/lv"))
	if got := s.Sample(h.fs, time.Unix(1000, 0)); len(got) != 2 || got[1].Mount != "/srv/data" {
		t.Errorf("disks = %+v", got)
	}
}

func TestDisksWithoutMountTable(t *testing.T) {
	h := newMultiDiskHost(t)
	h.diskstats(nil)
	got := h.sampler().Sample(h.fs, time.Unix(1000, 0))
	if len(got) != 1 || got[0].Mount != "/" || got[0].Total != 100<<30 {
		t.Errorf("disks = %+v", got)
	}
}

func TestDataMount(t *testing.T) {
	for _, tc := range []struct {
		m    mountEntry
		want bool
	}{
		{mountEntry{"/dev/sdb1", "/srv/data", "ext4"}, true},
		{mountEntry{"/dev/nvme0n1p1", "/mnt/fast", "xfs"}, true},
		{mountEntry{"/dev/sda2", "/boot", "ext4"}, false},
		{mountEntry{"/dev/sda1", "/boot/efi", "vfat"}, false},
		{mountEntry{"/dev/loop3", "/snap/lxd/1", "squashfs"}, false},
		{mountEntry{"tmpfs", "/run", "tmpfs"}, false},
		{mountEntry{"overlay", "/var/lib/docker/overlay2/x/merged", "overlay"}, false},
		{mountEntry{"/dev/sdb1", "/var/lib/docker", "ext4"}, false},
		{mountEntry{"/dev/mapper/root", "/", "ext4"}, false},
		{mountEntry{"tank/data", "/tank", "zfs"}, false},
	} {
		if got := dataMount(tc.m); got != tc.want {
			t.Errorf("dataMount(%+v) = %v, want %v", tc.m, got, tc.want)
		}
	}
	if got := unescapeMount(`/mnt/my\040disk\134x`); got != `/mnt/my disk\x` {
		t.Errorf("unescape = %q", got)
	}
}
