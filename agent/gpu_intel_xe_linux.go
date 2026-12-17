//go:build linux

package agent

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/henrygd/beszel/agent/utils"
	"github.com/henrygd/beszel/internal/entities/system"
	"golang.org/x/sys/unix"
)

// Intel GPUs on the xe driver have no busy percentage or VRAM use in sysfs.
// Like nvtop and gputop, the agent reads engine busy cycles and VRAM per DRM
// client from /proc/<pid>/fdinfo, and VRAM size and use with the xe query ioctl.

const (
	// xeSampleInterval is how often DRM clients are read. Busy cycles are
	// counters, so a longer interval keeps the average exact. Only clients that
	// open and close between two samples are missed.
	xeSampleInterval = 10 * time.Second
	// xeRescanInterval is how often every process is checked for DRM clients
	// again. New processes are checked at every sample.
	xeRescanInterval = 5 * time.Minute
	// xeMinProcessVram is the least VRAM a process needs to be listed.
	xeMinProcessVram = 1 << 20
	// xeFdinfoMaxSize is the largest fdinfo read. xe clients write about 1 KiB.
	xeFdinfoMaxSize = 16 * 1024
)

var procRoot = "/proc"

// xeEngineClasses are the engine classes xe reports in fdinfo, with the names
// intel_gpu_top uses for them.
var xeEngineClasses = [...]struct{ key, name string }{
	{"rcs", "Render/3D"},
	{"bcs", "Blitter"},
	{"vcs", "Video"},
	{"vecs", "VideoEnhance"},
	{"ccs", "Compute"},
}

// xeClient is the fdinfo of one DRM client, indexed by xeEngineClasses.
type xeClient struct {
	busy     [len(xeEngineClasses)]uint64 // drm-cycles-<class>
	total    [len(xeEngineClasses)]uint64 // drm-total-cycles-<class>
	capacity [len(xeEngineClasses)]uint64 // drm-engine-capacity-<class>
	engines  uint8                        // bit i set if class i has total cycles
	vram     uint64                       // drm-resident-vram*, bytes
}

// xeProc is a process with DRM file descriptors.
type xeProc struct {
	name string
	fds  []xeFd
}

// xeFd is a DRM file descriptor and the client it had when last read. A client
// open in several file descriptors is read once per sample.
type xeFd struct {
	fd    int
	id    uint64
	known bool
}

// xeSample is the xe data of one sample.
type xeSample struct {
	engines   map[string]float64 // busy percent per engine class; nil if unknown
	memUsed   float64            // MB
	memTotal  float64            // MB
	processes map[string]float64 // VRAM MB per process name
}

// xeGpu collects xe data for one card.
type xeGpu struct {
	pdev       string          // PCI address, as drm-pdev in fdinfo
	renderNode string          // render node for the query ioctl
	queryFd    int             // open render node; -1 if it couldn't be opened
	queryBuf   []byte          // ioctl output, kept on the heap
	readBuf    []byte          // fdinfo read buffer
	procs      map[int]*xeProc // nil entry: process has no DRM clients
	clients    map[uint64]xeClient
	lastSample time.Time
	lastRescan time.Time
	last       xeSample
	warned     bool
}

// newXeGpu returns an xe collector for the card, or nil if the card isn't on xe.
func newXeGpu(cardPath string) *xeGpu {
	devicePath := filepath.Join(cardPath, "device")
	uevent, err := utils.ReadStringFileLimited(filepath.Join(devicePath, "uevent"), 4096)
	if err != nil || !strings.Contains(uevent, "DRIVER=xe") {
		return nil
	}
	x := &xeGpu{queryFd: -1, readBuf: make([]byte, xeFdinfoMaxSize)}
	for line := range strings.SplitSeq(uevent, "\n") {
		if pdev, ok := strings.CutPrefix(strings.TrimSpace(line), "PCI_SLOT_NAME="); ok {
			x.pdev = pdev
		}
	}
	if x.pdev == "" {
		if real, err := filepath.EvalSymlinks(devicePath); err == nil {
			x.pdev = filepath.Base(real)
		}
	}
	if nodes, _ := filepath.Glob(filepath.Join(devicePath, "drm", "renderD*")); len(nodes) > 0 {
		x.renderNode = filepath.Join("/dev/dri", filepath.Base(nodes[0]))
	}
	return x
}

// sample returns the card's xe data. It reads the clients at most once per
// xeSampleInterval and returns the last data in between.
func (x *xeGpu) sample(now time.Time) xeSample {
	if !x.lastSample.IsZero() && now.Sub(x.lastSample) < xeSampleInterval && now.After(x.lastSample) {
		return x.last
	}
	x.lastSample = now
	denied := x.scanProcs(now)
	clients, procVram := x.readClients()

	var s xeSample
	if len(clients) > 0 {
		s.engines = x.engineUsage(clients)
	}
	x.clients = clients
	s.processes = topProcessVram(procVram)

	var clientVram uint64
	for _, c := range clients {
		clientVram += c.vram
	}
	total, used, ok := x.queryVram()
	if !ok || used == 0 {
		// Older kernels report VRAM use only to CAP_PERFMON.
		used = clientVram
	}
	s.memTotal = utils.BytesToMegabytes(float64(total))
	s.memUsed = utils.BytesToMegabytes(float64(used))

	if denied > 0 && !x.warned {
		x.warned = true
		slog.Warn("Can't read DRM clients of some processes; xe GPU usage and per-process VRAM only include the others. Run the agent as root or with CAP_SYS_PTRACE", "processes", denied)
	}
	x.last = s
	return s
}

// scanProcs updates the processes with DRM file descriptors. It checks new
// processes, and every process once per xeRescanInterval. It returns how many
// processes it couldn't check.
func (x *xeGpu) scanProcs(now time.Time) (denied int) {
	full := x.procs == nil || now.Sub(x.lastRescan) >= xeRescanInterval || now.Before(x.lastRescan)
	if full {
		x.lastRescan = now
	}
	dir, err := os.Open(procRoot)
	if err != nil {
		return 0
	}
	names, _ := dir.Readdirnames(-1)
	_ = dir.Close()

	self := os.Getpid()
	procs := make(map[int]*xeProc, len(x.procs))
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil || pid == self {
			continue
		}
		proc, known := x.procs[pid]
		if !known || full {
			proc, err = inspectDrmProc(pid)
			if errors.Is(err, fs.ErrPermission) {
				denied++
			}
		}
		procs[pid] = proc
	}
	x.procs = procs
	return denied
}

// inspectDrmProc returns the process if it has /dev/dri file descriptors.
func inspectDrmProc(pid int) (*xeProc, error) {
	fdDir := filepath.Join(procRoot, strconv.Itoa(pid), "fd")
	dir, err := os.Open(fdDir)
	if err != nil {
		return nil, err
	}
	names, err := dir.Readdirnames(-1)
	_ = dir.Close()
	if err != nil {
		return nil, err
	}
	var fds []xeFd
	for _, name := range names {
		link, err := os.Readlink(filepath.Join(fdDir, name))
		if err != nil || !strings.HasPrefix(link, "/dev/dri/") {
			continue
		}
		if fd, err := strconv.Atoi(name); err == nil {
			fds = append(fds, xeFd{fd: fd})
		}
	}
	if len(fds) == 0 {
		return nil, nil
	}
	comm, err := utils.ReadStringFileLimited(filepath.Join(procRoot, strconv.Itoa(pid), "comm"), 64)
	if err != nil {
		return nil, err
	}
	return &xeProc{name: strings.TrimSpace(comm), fds: fds}, nil
}

// readClients reads the fdinfo of every known DRM file descriptor of this card.
// A client can be open in several file descriptors and processes; it counts once,
// for the process with the lowest pid, and a file descriptor that had a client
// already read in this sample isn't read again. File descriptors of other cards
// and closed ones are forgotten until the process is checked again.
func (x *xeGpu) readClients() (clients map[uint64]xeClient, procVram map[string]uint64) {
	pids := make([]int, 0, 16)
	for pid, proc := range x.procs {
		if proc != nil {
			pids = append(pids, pid)
		}
	}
	slices.Sort(pids)

	clients = make(map[uint64]xeClient, len(x.clients))
	procVram = make(map[string]uint64)
	for _, pid := range pids {
		proc := x.procs[pid]
		kept := proc.fds[:0]
		for _, fd := range proc.fds {
			if _, seen := clients[fd.id]; seen && fd.known {
				kept = append(kept, fd)
				continue
			}
			client, id, ok := x.readFdinfo(pid, fd.fd)
			if !ok {
				continue
			}
			fd.id, fd.known = id, true
			kept = append(kept, fd)
			if _, seen := clients[id]; seen {
				continue
			}
			clients[id] = client
			procVram[proc.name] += client.vram
		}
		proc.fds = kept
		if len(kept) == 0 {
			x.procs[pid] = nil
		}
	}
	return clients, procVram
}

// readFdinfo reads one DRM client of this card. ok is false if the file
// descriptor is closed or belongs to another card or driver.
func (x *xeGpu) readFdinfo(pid, fd int) (client xeClient, id uint64, ok bool) {
	f, err := os.Open(filepath.Join(procRoot, strconv.Itoa(pid), "fdinfo", strconv.Itoa(fd)))
	if err != nil {
		return client, 0, false
	}
	n, _ := f.Read(x.readBuf)
	_ = f.Close()
	return parseXeFdinfo(x.readBuf[:n], x.pdev)
}

// parseXeFdinfo parses the fdinfo of a DRM client of the xe card at pdev.
func parseXeFdinfo(data []byte, pdev string) (client xeClient, id uint64, ok bool) {
	var isXe, isCard, hasID bool
	for len(data) > 0 {
		var line []byte
		line, data, _ = bytes.Cut(data, []byte{'\n'})
		key, value, found := bytes.Cut(line, []byte{':'})
		if !found || !bytes.HasPrefix(key, []byte("drm-")) {
			continue
		}
		value = bytes.TrimSpace(value)
		switch k := string(key[4:]); {
		case k == "driver":
			isXe = string(value) == "xe"
		case k == "pdev":
			isCard = pdev == "" || string(value) == pdev
		case k == "client-id":
			id, hasID = parseFdinfoUint(value), true
		case strings.HasPrefix(k, "resident-vram"):
			client.vram += parseFdinfoBytes(value)
		case strings.HasPrefix(k, "total-cycles-"):
			if i := xeEngineIndex(k[len("total-cycles-"):]); i >= 0 {
				client.total[i] = parseFdinfoUint(value)
				client.engines |= 1 << i
			}
		case strings.HasPrefix(k, "cycles-"):
			if i := xeEngineIndex(k[len("cycles-"):]); i >= 0 {
				client.busy[i] = parseFdinfoUint(value)
			}
		case strings.HasPrefix(k, "engine-capacity-"):
			if i := xeEngineIndex(k[len("engine-capacity-"):]); i >= 0 {
				client.capacity[i] = parseFdinfoUint(value)
			}
		}
	}
	return client, id, isXe && isCard && hasID
}

func xeEngineIndex(class string) int {
	for i, c := range xeEngineClasses {
		if c.key == class {
			return i
		}
	}
	return -1
}

func parseFdinfoUint(value []byte) uint64 {
	n, _ := strconv.ParseUint(string(value), 10, 64)
	return n
}

// parseFdinfoBytes parses a memory value such as "1024 KiB".
func parseFdinfoBytes(value []byte) uint64 {
	number, unit, _ := bytes.Cut(value, []byte{' '})
	n := parseFdinfoUint(number)
	switch string(bytes.TrimSpace(unit)) {
	case "KiB":
		return n << 10
	case "MiB":
		return n << 20
	case "GiB":
		return n << 30
	}
	return n
}

// engineUsage returns the busy percent of each engine class since the last
// sample: busy cycles over GPU cycles, summed over clients present in both.
func (x *xeGpu) engineUsage(clients map[uint64]xeClient) map[string]float64 {
	var busy [len(xeEngineClasses)]float64
	var present uint8
	for id, c := range clients {
		present |= c.engines
		prev, ok := x.clients[id]
		if !ok {
			continue
		}
		for i := range xeEngineClasses {
			if c.engines&prev.engines&(1<<i) == 0 || c.busy[i] < prev.busy[i] || c.total[i] <= prev.total[i] {
				continue
			}
			share := float64(c.busy[i]-prev.busy[i]) / float64(c.total[i]-prev.total[i])
			busy[i] += share / float64(max(c.capacity[i], 1))
		}
	}
	if x.clients == nil || present == 0 {
		return nil
	}
	engines := make(map[string]float64, len(xeEngineClasses))
	for i, c := range xeEngineClasses {
		if present&(1<<i) != 0 {
			engines[c.name] = utils.TwoDecimals(min(busy[i], 1) * 100)
		}
	}
	return engines
}

// topProcessVram returns VRAM MB per process name for the processes using the
// most, up to system.MaxGPUProcesses.
func topProcessVram(procVram map[string]uint64) map[string]float64 {
	names := make([]string, 0, len(procVram))
	for name, vram := range procVram {
		if vram >= xeMinProcessVram {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	slices.SortFunc(names, func(a, b string) int {
		if procVram[a] != procVram[b] {
			if procVram[a] > procVram[b] {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	names = names[:min(len(names), system.MaxGPUProcesses)]
	processes := make(map[string]float64, len(names))
	for _, name := range names {
		processes[name] = utils.BytesToMegabytes(float64(procVram[name]))
	}
	return processes
}

// drmXeDeviceQuery is struct drm_xe_device_query from xe_drm.h.
type drmXeDeviceQuery struct {
	Extensions uint64
	Query      uint32
	Size       uint32
	Data       uint64
	Reserved   [2]uint64
}

const (
	// drmIoctlXeDeviceQuery is DRM_IOWR(DRM_COMMAND_BASE + DRM_XE_DEVICE_QUERY, struct drm_xe_device_query).
	drmIoctlXeDeviceQuery = 3<<30 | uintptr(unsafe.Sizeof(drmXeDeviceQuery{}))<<16 | 'd'<<8 | 0x40
	// drmXeDeviceQueryMemRegions is DRM_XE_DEVICE_QUERY_MEM_REGIONS.
	drmXeDeviceQueryMemRegions = 1
	// drmXeMemRegionClassVram is DRM_XE_MEM_REGION_CLASS_VRAM.
	drmXeMemRegionClassVram = 1
	// drmXeMemRegionSize is sizeof(struct drm_xe_mem_region).
	drmXeMemRegionSize = 88
)

// queryVram returns the size and use of the card's VRAM in bytes. It needs
// read access to the render node, which it keeps open.
func (x *xeGpu) queryVram() (total, used uint64, ok bool) {
	if x.queryFd < 0 {
		if x.renderNode == "" || x.queryBuf != nil {
			return 0, 0, false
		}
		fd, err := unix.Open(x.renderNode, unix.O_RDWR|unix.O_CLOEXEC, 0)
		if err != nil {
			x.queryBuf = []byte{} // don't try again
			slog.Debug("Can't open xe render node for VRAM size", "node", x.renderNode, "err", err)
			return 0, 0, false
		}
		x.queryFd = fd
	}
	query := drmXeDeviceQuery{Query: drmXeDeviceQueryMemRegions}
	if err := xeIoctl(x.queryFd, &query); err != nil || query.Size < 8 {
		slog.Debug("xe memory region query failed", "err", err)
		return 0, 0, false
	}
	if len(x.queryBuf) != int(query.Size) {
		x.queryBuf = make([]byte, query.Size)
	}
	query.Data = uint64(uintptr(unsafe.Pointer(&x.queryBuf[0])))
	err := xeIoctl(x.queryFd, &query)
	runtime.KeepAlive(x.queryBuf)
	if err != nil {
		slog.Debug("xe memory region query failed", "err", err)
		return 0, 0, false
	}
	return parseXeMemRegions(x.queryBuf)
}

func xeIoctl(fd int, query *drmXeDeviceQuery) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), drmIoctlXeDeviceQuery, uintptr(unsafe.Pointer(query)))
	if errno != 0 {
		return errno
	}
	return nil
}

// parseXeMemRegions sums the VRAM regions of struct drm_xe_query_mem_regions.
func parseXeMemRegions(buf []byte) (total, used uint64, ok bool) {
	if len(buf) < 8 {
		return 0, 0, false
	}
	count := int(binary.NativeEndian.Uint32(buf))
	for i := range count {
		region := buf[8+i*drmXeMemRegionSize:]
		if len(region) < drmXeMemRegionSize {
			break
		}
		if binary.NativeEndian.Uint16(region) != drmXeMemRegionClassVram {
			continue
		}
		total += binary.NativeEndian.Uint64(region[8:])
		used += binary.NativeEndian.Uint64(region[16:])
	}
	return total, used, total > 0
}
