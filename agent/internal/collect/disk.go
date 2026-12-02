package collect

import (
	"bufio"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kutluhangil/pulse/agent/internal/model"
)

const (
	diskSectorBytes = 512 // /proc/diskstats always counts 512-byte sectors
	maxDisks        = 8
)

// diskFSTypes are filesystems that live on a real block device. tmpfs,
// overlay, squashfs, proc and the like never show up as a disk.
var diskFSTypes = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "f2fs": true,
	"jfs": true, "reiserfs": true, "exfat": true, "vfat": true, "ntfs": true, "ntfs3": true,
}

type ioCounters struct{ readBytes, writeBytes uint64 }

// physicalDisks lists block devices backed by hardware (they have a "device"
// link); loop, dm and ram devices are skipped so I/O is not double counted.
func physicalDisks(fs HostFS) map[string]bool {
	out := map[string]bool{}
	entries, err := os.ReadDir(fs.sys("block"))
	if err != nil {
		return out
	}
	for _, e := range entries {
		if _, err := os.Stat(fs.sys("block", e.Name(), "device")); err == nil {
			out[e.Name()] = true
		}
	}
	return out
}

// readDiskStats returns the byte counters of every device in /proc/diskstats.
func readDiskStats(path string) (map[string]ioCounters, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]ioCounters{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 10 {
			continue
		}
		r, _ := strconv.ParseUint(fields[5], 10, 64)
		w, _ := strconv.ParseUint(fields[9], 10, 64)
		out[fields[2]] = ioCounters{readBytes: r * diskSectorBytes, writeBytes: w * diskSectorBytes}
	}
	return out, sc.Err()
}

type mountEntry struct{ source, mount, fsType string }

// hostMounts reads the host's mount table. PID 1's view is the host's even
// when the agent runs in a container; /proc/mounts is the fallback.
func hostMounts(fs HostFS) []mountEntry {
	for _, p := range []string{fs.proc("1", "mounts"), fs.proc("mounts")} {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		var out []mountEntry
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) >= 3 {
				out = append(out, mountEntry{source: unescapeMount(fields[0]), mount: unescapeMount(fields[1]), fsType: fields[2]})
			}
		}
		f.Close()
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

// unescapeMount decodes the octal escapes (\040 for a space) of /proc/mounts.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// dataMount reports whether a mount is a disk worth listing besides "/".
func dataMount(m mountEntry) bool {
	if m.mount == "/" || !diskFSTypes[m.fsType] || !strings.HasPrefix(m.source, "/dev/") {
		return false
	}
	for _, skip := range []string{"/boot", "/snap", "/var/snap", "/var/lib/docker"} {
		if m.mount == skip || strings.HasPrefix(m.mount, skip+"/") {
			return false
		}
	}
	return true
}

func deviceName(source string) string {
	return strings.TrimPrefix(strings.TrimPrefix(source, "/dev/mapper/"), "/dev/")
}

// statName maps a mount source to its /proc/diskstats name: "/dev/sdb1" is
// "sdb1", and a device-mapper name is looked up as "dm-N".
func statName(fs HostFS, source string) string {
	if !strings.HasPrefix(source, "/dev/mapper/") {
		return filepath.Base(source)
	}
	want := deviceName(source)
	matches, _ := filepath.Glob(fs.sys("block", "dm-*", "dm", "name"))
	for _, m := range matches {
		if name, err := readTrim(m); err == nil && name == want {
			return filepath.Base(filepath.Dir(filepath.Dir(m)))
		}
	}
	return ""
}

type diskTarget struct {
	model.Disk
	stat string // name in /proc/diskstats, "" when unknown
}

// diskTargets lists the root filesystem first, then every other mounted disk
// by mount path. A mount must be visible through fs.Root: in the container a
// disk the host mounts later only appears there if the bind mount propagates
// (rslave). An invisible one would stat as the root filesystem, so it is
// skipped by comparing device IDs.
func (s *diskSampler) diskTargets(fs HostFS) []diskTarget {
	mounts := hostMounts(fs)
	root := diskTarget{Disk: model.Disk{Mount: "/"}}
	for _, m := range mounts {
		if m.mount == "/" && m.source != "overlay" && m.source != "rootfs" {
			root.Device = deviceName(m.source)
			break
		}
	}
	out := []diskTarget{root}
	rootID, err := s.devID(fs.Root)
	if err != nil {
		return out
	}
	seen := map[string]bool{}
	var extra []diskTarget
	for _, m := range mounts {
		if !dataMount(m) || seen[m.source] {
			continue
		}
		id, err := s.devID(fs.root(m.mount))
		if err != nil || id == rootID {
			continue
		}
		seen[m.source] = true
		extra = append(extra, diskTarget{Disk: model.Disk{Mount: m.mount, Device: deviceName(m.source)}, stat: statName(fs, m.source)})
	}
	sort.Slice(extra, func(i, j int) bool { return extra[i].Mount < extra[j].Mount })
	if len(extra) > maxDisks-1 {
		extra = extra[:maxDisks-1]
	}
	return append(out, extra...)
}

type diskSampler struct {
	prev   map[string]ioCounters
	prevAt time.Time

	// Overridable in tests; nil means the real syscalls.
	statFS func(string) (fsStat, error)
	devID  func(string) (uint64, error)
}

// Sample returns the root filesystem first, then every other mounted disk.
// The mount table is read on each call, so a disk mounted or unmounted while
// the agent runs appears or disappears without a restart.
//
// The root entry's read/write rates are machine-wide (all physical disks), as
// they were before more disks were listed; the others report their own device.
func (s *diskSampler) Sample(fs HostFS, now time.Time) []model.Disk {
	if s.statFS == nil {
		s.statFS = statFS
	}
	if s.devID == nil {
		s.devID = deviceID
	}
	targets := s.diskTargets(fs)
	cur, err := readDiskStats(fs.proc("diskstats"))
	secs := 0.0
	if err == nil && !s.prevAt.IsZero() {
		secs = now.Sub(s.prevAt).Seconds()
	}
	out := make([]model.Disk, 0, len(targets))
	for i, t := range targets {
		d := t.Disk
		path := fs.Root
		if i > 0 {
			path = fs.root(d.Mount)
		}
		if st, err := s.statFS(path); err == nil {
			d.Total, d.Free = st.total, st.avail
			d.Used = st.total - st.free
		} else if i > 0 {
			continue
		}
		if secs > 0 {
			var moved ioCounters
			switch {
			case i == 0:
				moved = s.moved(cur, physicalDisks(fs))
			case t.stat != "":
				moved = s.moved(cur, map[string]bool{t.stat: true})
			}
			d.ReadBps = rate(0, moved.readBytes, secs)
			d.WriteBps = rate(0, moved.writeBytes, secs)
		}
		out = append(out, d)
	}
	if err == nil {
		s.prev, s.prevAt = cur, now
	}
	return out
}

// moved sums the bytes read and written since the previous sample on the
// given devices. A device that is new or whose counters went backwards adds
// nothing, so plugging a disk in never shows up as a spike.
func (s *diskSampler) moved(cur map[string]ioCounters, devices map[string]bool) ioCounters {
	var m ioCounters
	for name := range devices {
		c, ok := cur[name]
		p, had := s.prev[name]
		if !ok || !had {
			continue
		}
		if c.readBytes >= p.readBytes {
			m.readBytes += c.readBytes - p.readBytes
		}
		if c.writeBytes >= p.writeBytes {
			m.writeBytes += c.writeBytes - p.writeBytes
		}
	}
	return m
}

// rate returns bytes per second between two monotonically increasing counters.
// A counter reset (reboot, wrap) yields 0 rather than a huge spike.
func rate(prev, cur uint64, secs float64) uint64 {
	if secs <= 0 || cur < prev {
		return 0
	}
	return uint64(float64(cur-prev) / secs)
}
