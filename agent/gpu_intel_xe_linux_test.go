//go:build linux

package agent

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/entities/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testXePdev = "0000:04:00.0"

// xeFdinfo returns fdinfo text of an xe client with render and compute cycles.
func xeFdinfo(pdev string, clientID, rcsBusy, ccsBusy, totalCycles uint64, vramKiB uint64) string {
	return fmt.Sprintf(`pos:	0
flags:	02100002
mnt_id:	26
ino:	1063
drm-driver:	xe
drm-client-id:	%d
drm-pdev:	%s
drm-total-system:	4 KiB
drm-resident-system:	4 KiB
drm-total-vram0:	%d KiB
drm-resident-vram0:	%d KiB
drm-cycles-rcs:	%d
drm-total-cycles-rcs:	%d
drm-cycles-bcs:	0
drm-total-cycles-bcs:	%d
drm-cycles-ccs:	%d
drm-total-cycles-ccs:	%d
drm-engine-capacity-ccs:	4
`, clientID, pdev, vramKiB, vramKiB, rcsBusy, totalCycles, totalCycles, ccsBusy, totalCycles)
}

func TestParseXeFdinfo(t *testing.T) {
	client, id, ok := parseXeFdinfo([]byte(xeFdinfo(testXePdev, 42, 100, 300, 1000, 2048)), testXePdev)
	require.True(t, ok)
	assert.Equal(t, uint64(42), id)
	assert.Equal(t, uint64(2048<<10), client.vram)
	assert.Equal(t, uint64(100), client.busy[0])
	assert.Equal(t, uint64(1000), client.total[0])
	assert.Equal(t, uint64(300), client.busy[4])
	assert.Equal(t, uint64(4), client.capacity[4])
	assert.Equal(t, uint8(0b10011), client.engines, "rcs, bcs and ccs")

	_, _, ok = parseXeFdinfo([]byte(xeFdinfo("0000:03:00.0", 42, 0, 0, 1, 0)), testXePdev)
	assert.False(t, ok, "other card")

	_, _, ok = parseXeFdinfo([]byte("drm-driver:\ti915\ndrm-client-id:\t1\ndrm-pdev:\t"+testXePdev+"\n"), testXePdev)
	assert.False(t, ok, "other driver")
}

func TestParseFdinfoBytes(t *testing.T) {
	assert.Equal(t, uint64(12), parseFdinfoBytes([]byte("12")))
	assert.Equal(t, uint64(3<<10), parseFdinfoBytes([]byte("3 KiB")))
	assert.Equal(t, uint64(5<<20), parseFdinfoBytes([]byte("5 MiB")))
	assert.Equal(t, uint64(2<<30), parseFdinfoBytes([]byte("2 GiB")))
}

func TestXeEngineUsage(t *testing.T) {
	x := &xeGpu{}
	parse := func(text string) xeClient {
		c, _, ok := parseXeFdinfo([]byte(text), testXePdev)
		require.True(t, ok)
		return c
	}
	first := map[uint64]xeClient{
		1: parse(xeFdinfo(testXePdev, 1, 0, 0, 1000, 0)),
		2: parse(xeFdinfo(testXePdev, 2, 0, 0, 1000, 0)),
	}
	assert.Nil(t, x.engineUsage(first), "no usage before a second sample")
	x.clients = first

	second := map[uint64]xeClient{
		// 25% render, and compute busy on two of four engines
		1: parse(xeFdinfo(testXePdev, 1, 250, 2000, 2000, 0)),
		// 50% render
		2: parse(xeFdinfo(testXePdev, 2, 500, 0, 2000, 0)),
		// new client, not counted yet
		3: parse(xeFdinfo(testXePdev, 3, 900, 900, 2000, 0)),
	}
	engines := x.engineUsage(second)
	assert.Equal(t, map[string]float64{"Render/3D": 75, "Blitter": 0, "Compute": 50}, engines)

	x.clients = second
	third := map[uint64]xeClient{
		1: parse(xeFdinfo(testXePdev, 1, 1250, 2000, 3000, 0)),
		2: parse(xeFdinfo(testXePdev, 2, 1500, 0, 3000, 0)),
	}
	assert.Equal(t, 100.0, x.engineUsage(third)["Render/3D"], "clamped to 100%")
}

func TestTopProcessVram(t *testing.T) {
	procVram := map[string]uint64{"tiny": 1000}
	for i := range system.MaxGPUProcesses + 2 {
		procVram["p"+strconv.Itoa(i)] = uint64(i+1) << 20
	}
	top := topProcessVram(procVram)
	assert.Len(t, top, system.MaxGPUProcesses)
	assert.NotContains(t, top, "tiny")
	assert.NotContains(t, top, "p0")
	assert.Equal(t, float64(system.MaxGPUProcesses+2), top["p"+strconv.Itoa(system.MaxGPUProcesses+1)])
	assert.Nil(t, topProcessVram(map[string]uint64{"tiny": 1000}))
}

func TestParseXeMemRegions(t *testing.T) {
	buf := make([]byte, 8+3*drmXeMemRegionSize)
	binary.NativeEndian.PutUint32(buf, 3)
	region := func(i int, class uint16, total, used uint64) {
		r := buf[8+i*drmXeMemRegionSize:]
		binary.NativeEndian.PutUint16(r, class)
		binary.NativeEndian.PutUint64(r[8:], total)
		binary.NativeEndian.PutUint64(r[16:], used)
	}
	region(0, 0, 64<<30, 5<<30) // system memory
	region(1, drmXeMemRegionClassVram, 16<<30, 3<<30)
	region(2, drmXeMemRegionClassVram, 16<<30, 1<<30)
	total, used, ok := parseXeMemRegions(buf)
	require.True(t, ok)
	assert.Equal(t, uint64(32<<30), total)
	assert.Equal(t, uint64(4<<30), used)

	_, _, ok = parseXeMemRegions(buf[:8])
	assert.False(t, ok)
}

// fakeProc is a /proc tree for xe tests.
type fakeProc struct {
	t    *testing.T
	root string
}

func newFakeProc(t *testing.T) *fakeProc {
	t.Helper()
	root := t.TempDir()
	old := procRoot
	procRoot = root
	t.Cleanup(func() { procRoot = old })
	return &fakeProc{t: t, root: root}
}

func (p *fakeProc) addFd(pid int, comm string, fd int, target, fdinfo string) {
	p.t.Helper()
	dir := filepath.Join(p.root, strconv.Itoa(pid))
	require.NoError(p.t, os.MkdirAll(filepath.Join(dir, "fd"), 0o755))
	require.NoError(p.t, os.MkdirAll(filepath.Join(dir, "fdinfo"), 0o755))
	require.NoError(p.t, os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644))
	link := filepath.Join(dir, "fd", strconv.Itoa(fd))
	_ = os.Remove(link)
	require.NoError(p.t, os.Symlink(target, link))
	p.setFdinfo(pid, fd, fdinfo)
}

func (p *fakeProc) setFdinfo(pid, fd int, fdinfo string) {
	p.t.Helper()
	require.NoError(p.t, os.WriteFile(filepath.Join(p.root, strconv.Itoa(pid), "fdinfo", strconv.Itoa(fd)), []byte(fdinfo), 0o644))
}

func TestXeGpuSample(t *testing.T) {
	proc := newFakeProc(t)
	// ollama has the client open twice, and a child shares it: counted once.
	proc.addFd(4000001, "ollama", 7, "/dev/dri/renderD129", xeFdinfo(testXePdev, 10, 0, 0, 1000, 3<<20))
	proc.addFd(4000001, "ollama", 8, "/dev/dri/renderD129", xeFdinfo(testXePdev, 10, 0, 0, 1000, 3<<20))
	proc.addFd(4000002, "ollama-runner", 3, "/dev/dri/renderD129", xeFdinfo(testXePdev, 10, 0, 0, 1000, 3<<20))
	proc.addFd(4000003, "kwin_wayland", 9, "/dev/dri/card0", xeFdinfo(testXePdev, 11, 0, 0, 1000, 200<<10))
	// client of another GPU and a file that isn't a GPU
	proc.addFd(4000004, "firefox", 5, "/dev/dri/renderD128", xeFdinfo("0000:00:02.0", 12, 0, 0, 1000, 500<<10))
	proc.addFd(4000005, "bash", 1, "/dev/null", "pos:\t0\n")

	x := &xeGpu{pdev: testXePdev, queryFd: -1, readBuf: make([]byte, xeFdinfoMaxSize)}
	start := time.Unix(1_700_000_000, 0)
	s := x.sample(start)
	assert.Nil(t, s.engines, "no usage from the first sample")
	assert.Equal(t, map[string]float64{"ollama": 3072, "kwin_wayland": 200}, s.processes)
	assert.Equal(t, 3272.0, s.memUsed, "VRAM of the clients without the query ioctl")
	assert.Zero(t, s.memTotal)
	assert.Nil(t, x.procs[4000004], "fd of another GPU forgotten")
	assert.Nil(t, x.procs[4000005])

	proc.setFdinfo(4000001, 7, xeFdinfo(testXePdev, 10, 0, 1200, 3000, 3<<20))
	proc.setFdinfo(4000001, 8, xeFdinfo(testXePdev, 10, 0, 1200, 3000, 3<<20))
	proc.setFdinfo(4000002, 3, xeFdinfo(testXePdev, 10, 0, 1200, 3000, 3<<20))
	proc.setFdinfo(4000003, 9, xeFdinfo(testXePdev, 11, 400, 0, 3000, 200<<10))
	// a new process opens the GPU between samples
	proc.addFd(4000006, "python3", 4, "/dev/dri/renderD129", xeFdinfo(testXePdev, 13, 0, 0, 3000, 2<<20))

	assert.Equal(t, s, x.sample(start.Add(5*time.Second)), "cached within the sample interval")

	s = x.sample(start.Add(xeSampleInterval))
	assert.Equal(t, map[string]float64{"Render/3D": 20, "Blitter": 0, "Compute": 15}, s.engines)
	assert.Equal(t, map[string]float64{"ollama": 3072, "python3": 2048, "kwin_wayland": 200}, s.processes)
}

func TestIntelSysfsXeCardReportsEnginesAndVram(t *testing.T) {
	_, cardPath, hwmonPath := setupIntelSysfsTest(t)
	devicePath := filepath.Join(cardPath, "device")
	writeIntelSysfsFile(t, devicePath, "vendor", "0x8086\n")
	writeIntelSysfsFile(t, devicePath, "uevent", "DRIVER=xe\nPCI_SLOT_NAME="+testXePdev+"\n")
	writeIntelSysfsFile(t, hwmonPath, "name", "xe\n")
	writeIntelSysfsFile(t, hwmonPath, "energy1_input", "1000000\n")

	proc := newFakeProc(t)
	proc.addFd(4000001, "ollama", 7, "/dev/dri/renderD129", xeFdinfo(testXePdev, 10, 0, 0, 1000, 1<<20))

	cards, err := discoverIntelSysfsCards()
	require.NoError(t, err)
	require.Len(t, cards, 1)
	require.NotNil(t, cards[0].xe)
	assert.Equal(t, testXePdev, cards[0].xe.pdev)

	gm := &GPUManager{GpuDataMap: make(map[string]*system.GPUData)}
	start := time.Unix(1_700_000_000, 0)
	setIntelSysfsTime(t, start)
	require.True(t, gm.updateIntelSysfsGpuData(cardPath, hwmonPath, cards[0].xe))

	proc.setFdinfo(4000001, 7, xeFdinfo(testXePdev, 10, 0, 800, 2000, 1<<20))
	writeIntelSysfsFile(t, hwmonPath, "energy1_input", "41000000\n")
	setIntelSysfsTime(t, start.Add(xeSampleInterval))
	require.True(t, gm.updateIntelSysfsGpuData(cardPath, hwmonPath, cards[0].xe))

	data := gm.GetCurrentData(defaultDataCacheTimeMs)["card0"]
	assert.Equal(t, 10.0, data.Usage, "busiest engine, averaged over both samples")
	assert.Equal(t, 10.0, data.Engines["Compute"], "engines start with the second sample")
	assert.Equal(t, 1024.0, data.MemoryUsed)
	assert.Equal(t, map[string]float64{"ollama": 1024}, data.MemoryByProcess)
	assert.Equal(t, 2.0, data.Power, "40 J over 10 s, averaged with the first sample")
}

func TestNewXeGpuSkipsOtherDrivers(t *testing.T) {
	_, cardPath, _ := setupIntelSysfsTest(t)
	writeIntelSysfsFile(t, filepath.Join(cardPath, "device"), "uevent", "DRIVER=i915\nPCI_SLOT_NAME=0000:00:02.0\n")
	assert.Nil(t, newXeGpu(cardPath))
}
