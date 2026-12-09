package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
)

// --- machine-resources-v1 ----------------------------------------------------

type fakeMachineSampler struct {
	metrics MachineMetrics
}

func (f *fakeMachineSampler) Sample() MachineMetrics { return f.metrics }

func machineU64(value uint64) *uint64 { return &value }
func machineInt(value int) *int       { return &value }

func fixedMachineMetrics() MachineMetrics {
	return MachineMetrics{
		DiskUsedBytes:        machineU64(300),
		DiskFreeBytes:        machineU64(700),
		DiskTotalBytes:       machineU64(1000),
		MemoryAvailableBytes: machineU64(2_000_000_000),
		MemoryTotalBytes:     machineU64(8_000_000_000),
		CPUPercent:           machineInt(42),
		CPUMillicores:        4000,
		CheckedAt:            "2026-12-09T12:00:00.000Z",
	}
}

func machineFixture(t *testing.T, sampler MachineSampler, canBeResponsible func(string) bool) (*Router, string) {
	t.Helper()
	dir := t.TempDir()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithHostResources(MachineResourcesDeps{
		Dir:              dir,
		Sampler:          sampler,
		CanBeResponsible: canBeResponsible,
	})
	if len(announced) != 1 || announced[0] != MachineResourcesCapability {
		t.Fatalf("announced = %v, want [machine-resources-v1]", announced)
	}
	if !hostCapabilityAnnounced(router, MachineResourcesCapability) {
		t.Fatal("machine-resources-v1 not in Capabilities() after attach")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithHostResources: %v", err)
	}
	return router, dir
}

type wireMachineMetrics struct {
	DiskUsedBytes        *uint64 `json:"diskUsedBytes"`
	DiskFreeBytes        *uint64 `json:"diskFreeBytes"`
	DiskTotalBytes       *uint64 `json:"diskTotalBytes"`
	MemoryAvailableBytes *uint64 `json:"memoryAvailableBytes"`
	MemoryTotalBytes     *uint64 `json:"memoryTotalBytes"`
	CPUPercent           *int    `json:"cpuPercent"`
	CPUMillicores        uint64  `json:"cpuMillicores"`
	CheckedAt            string  `json:"checkedAt"`
}

type wireMachineAlerts struct {
	DiskPercent         int     `json:"diskPercent"`
	MemoryPercent       int     `json:"memoryPercent"`
	CPUPercent          int     `json:"cpuPercent"`
	ResponsibleMemberID *string `json:"responsibleMemberId"`
}

func TestHostResourcesMetricsFakeSampler(t *testing.T) {
	router, _ := machineFixture(t, &fakeMachineSampler{metrics: fixedMachineMetrics()}, nil)

	res := dispatchJSON(t, router, "POST", MachineMetricsRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("metrics status = %d, want 200 (%v)", res.Status, res.Body)
	}
	got := decodeMemoryBody[wireMachineMetrics](t, res)
	want := fixedMachineMetrics()
	if got.DiskUsedBytes == nil || *got.DiskUsedBytes != *want.DiskUsedBytes ||
		got.DiskFreeBytes == nil || *got.DiskFreeBytes != *want.DiskFreeBytes ||
		got.DiskTotalBytes == nil || *got.DiskTotalBytes != *want.DiskTotalBytes ||
		got.MemoryAvailableBytes == nil || *got.MemoryAvailableBytes != *want.MemoryAvailableBytes ||
		got.MemoryTotalBytes == nil || *got.MemoryTotalBytes != *want.MemoryTotalBytes ||
		got.CPUPercent == nil || *got.CPUPercent != 42 ||
		got.CPUMillicores != 4000 || got.CheckedAt != want.CheckedAt {
		t.Fatalf("metrics = %+v, want the fake sampler snapshot", got)
	}
	raw := decodeMemoryBody[map[string]json.RawMessage](t, res)
	if len(raw) != 8 {
		t.Fatalf("metrics keys = %d, want exactly the 8 codec fields (%v)", len(raw), raw)
	}
	if res := dispatchJSON(t, router, "POST", MachineMetricsRoute, `{"x":1}`); res.Status != 400 {
		t.Fatalf("metrics with body status = %d, want 400", res.Status)
	}
}

func TestHostResourcesMetricsNullsAndSanitize(t *testing.T) {
	fake := &fakeMachineSampler{metrics: MachineMetrics{
		DiskUsedBytes: machineU64(maxSafeCount + 1), // past the JS safe integer
		CPUPercent:    machineInt(150),              // outside 0..100
		CPUMillicores: maxSafeCount + 5,
		CheckedAt:     strings.Repeat("x", 65), // over the string(64) codec bound
	}}
	router, _ := machineFixture(t, fake, nil)
	res := dispatchJSON(t, router, "POST", MachineMetricsRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("metrics status = %d, want 200 (%v)", res.Status, res.Body)
	}
	text, _ := json.Marshal(res.Body)
	for _, want := range []string{
		`"diskUsedBytes":null`, `"diskFreeBytes":null`, `"memoryAvailableBytes":null`,
		`"cpuPercent":null`, fmt.Sprintf(`"cpuMillicores":%d`, maxSafeCount),
	} {
		if !strings.Contains(string(text), want) {
			t.Errorf("metrics wire %s missing %s", text, want)
		}
	}
	got := decodeMemoryBody[wireMachineMetrics](t, res)
	if got.CheckedAt == "" || utf16Len(got.CheckedAt) > 64 {
		t.Fatalf("checkedAt restamped = %q, want a bounded stamp", got.CheckedAt)
	}
}

func TestHostResourcesAlertsDefaultsAndRoundTrip(t *testing.T) {
	router, dir := machineFixture(t, &fakeMachineSampler{}, nil)

	read := func(r *Router) wireMachineAlerts {
		res := dispatchJSON(t, r, "POST", MachineAlertsRoute, `{}`)
		if res.Status != 200 {
			t.Fatalf("alerts status = %d, want 200 (%v)", res.Status, res.Body)
		}
		return decodeMemoryBody[wireMachineAlerts](t, res)
	}
	if got := read(router); got.DiskPercent != 90 || got.MemoryPercent != 90 ||
		got.CPUPercent != 95 || got.ResponsibleMemberID != nil {
		t.Fatalf("default alerts = %+v, want 90/90/95/null", got)
	}

	res := dispatchJSON(t, router, "POST", MachineAlertsUpdateRoute,
		`{"diskPercent":50,"memoryPercent":99,"cpuPercent":75,"responsibleMemberId":null}`)
	if res.Status != 200 {
		t.Fatalf("alerts update (bounds) status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := read(router); got.DiskPercent != 50 || got.MemoryPercent != 99 || got.CPUPercent != 75 {
		t.Fatalf("alerts after update = %+v, want 50/99/75", got)
	}
	if _, err := os.Stat(filepath.Join(dir, machineAlertsPreferenceFile)); err != nil {
		t.Fatalf("alerts preference file missing: %v", err)
	}

	// A fresh router over the same userData reads the saved values.
	fresh := NewRouter(newFakeStore(), "test")
	fresh.WithHostResources(MachineResourcesDeps{Dir: dir, Sampler: &fakeMachineSampler{}})
	if got := read(fresh); got.DiskPercent != 50 || got.MemoryPercent != 99 || got.CPUPercent != 75 {
		t.Fatalf("alerts after reopen = %+v, want persisted 50/99/75", got)
	}

	// A corrupt file reads as the defaults, whole.
	if err := os.WriteFile(filepath.Join(dir, machineAlertsPreferenceFile), []byte("{nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := read(fresh); got.DiskPercent != 90 || got.CPUPercent != 95 {
		t.Fatalf("alerts after corrupt file = %+v, want defaults", got)
	}
}

func TestHostResourcesAlertsValidation(t *testing.T) {
	router, _ := machineFixture(t, &fakeMachineSampler{}, nil)
	seed := `{"diskPercent":60,"memoryPercent":70,"cpuPercent":80,"responsibleMemberId":null}`
	if res := dispatchJSON(t, router, "POST", MachineAlertsUpdateRoute, seed); res.Status != 200 {
		t.Fatalf("seed update status = %d, want 200", res.Status)
	}
	longID, _ := json.Marshal(map[string]any{
		"diskPercent": 60, "memoryPercent": 70, "cpuPercent": 80,
		"responsibleMemberId": strings.Repeat("m", 129),
	})
	invalids := []string{
		`{"diskPercent":49,"memoryPercent":70,"cpuPercent":80,"responsibleMemberId":null}`,
		`{"diskPercent":100,"memoryPercent":70,"cpuPercent":80,"responsibleMemberId":null}`,
		`{"diskPercent":0,"memoryPercent":70,"cpuPercent":80,"responsibleMemberId":null}`,
		`{"diskPercent":-1,"memoryPercent":70,"cpuPercent":80,"responsibleMemberId":null}`,
		`{"diskPercent":60.5,"memoryPercent":70,"cpuPercent":80,"responsibleMemberId":null}`,
		`{"diskPercent":"60","memoryPercent":70,"cpuPercent":80,"responsibleMemberId":null}`,
		`{"diskPercent":null,"memoryPercent":70,"cpuPercent":80,"responsibleMemberId":null}`,
		`{"diskPercent":60,"memoryPercent":70,"cpuPercent":80}`,
		`{"diskPercent":60,"memoryPercent":70,"cpuPercent":80,"responsibleMemberId":42}`,
		`{"diskPercent":60,"memoryPercent":70,"cpuPercent":80,"responsibleMemberId":""}`,
		`{"diskPercent":60,"memoryPercent":70,"cpuPercent":80,"responsibleMemberId":"  "}`,
		`{"diskPercent":60,"memoryPercent":70,"cpuPercent":80,"responsibleMemberId":null,"extra":1}`,
		string(longID),
	}
	for _, body := range invalids {
		if res := dispatchJSON(t, router, "POST", MachineAlertsUpdateRoute, body); res.Status != 400 {
			t.Errorf("alerts update %s status = %d, want 400", body, res.Status)
		}
	}
	res := dispatchJSON(t, router, "POST", MachineAlertsRoute, `{}`)
	got := decodeMemoryBody[wireMachineAlerts](t, res)
	if got.DiskPercent != 60 || got.MemoryPercent != 70 || got.CPUPercent != 80 {
		t.Fatalf("alerts after invalids = %+v, want unchanged seed", got)
	}
}

func TestHostResourcesResponsibleGate(t *testing.T) {
	body := `{"diskPercent":60,"memoryPercent":70,"cpuPercent":80,"responsibleMemberId":"owner-1"}`

	// No member seam: only null is accepted (Bun with no eligible member).
	router, _ := machineFixture(t, &fakeMachineSampler{}, nil)
	if res := dispatchJSON(t, router, "POST", MachineAlertsUpdateRoute, body); res.Status != 400 {
		t.Fatalf("responsible without seam status = %d, want 400", res.Status)
	}

	// Seam accepting one member: that member stores, others refuse.
	router2, _ := machineFixture(t, &fakeMachineSampler{}, func(id string) bool { return id == "owner-1" })
	if res := dispatchJSON(t, router2, "POST", MachineAlertsUpdateRoute, body); res.Status != 200 {
		t.Fatalf("responsible accepted status = %d, want 200 (%v)", res.Status, res.Body)
	}
	res := dispatchJSON(t, router2, "POST", MachineAlertsRoute, `{}`)
	if got := decodeMemoryBody[wireMachineAlerts](t, res); got.ResponsibleMemberID == nil || *got.ResponsibleMemberID != "owner-1" {
		t.Fatalf("responsible after update = %+v, want owner-1", got)
	}
	other := `{"diskPercent":60,"memoryPercent":70,"cpuPercent":80,"responsibleMemberId":"someone-else"}`
	if res := dispatchJSON(t, router2, "POST", MachineAlertsUpdateRoute, other); res.Status != 400 {
		t.Fatalf("responsible rejected status = %d, want 400", res.Status)
	}
}

func TestHostResourcesAdminGateAndNoDir(t *testing.T) {
	router, _ := machineFixture(t, &fakeMachineSampler{}, nil)
	ctx := context.Background()
	routes := []struct{ path, body string }{
		{MachineMetricsRoute, `{}`},
		{MachineAlertsRoute, `{}`},
		{MachineAlertsUpdateRoute, `{"diskPercent":60,"memoryPercent":70,"cpuPercent":80,"responsibleMemberId":null}`},
	}
	for _, route := range routes {
		res := router.DispatchPeer(ctx, "POST", route.path, memberPeer("member"), json.RawMessage(route.body))
		if res.Status != 403 {
			t.Errorf("member %s status = %d, want 403", route.path, res.Status)
		}
		res = router.DispatchPeer(ctx, "POST", route.path, memberPeer("admin"), json.RawMessage(route.body))
		if res.Status != 200 {
			t.Errorf("admin %s status = %d, want 200 (%v)", route.path, res.Status, res.Body)
		}
	}

	bare := NewRouter(newFakeStore(), "test")
	if announced := bare.WithHostResources(MachineResourcesDeps{}); announced != nil {
		t.Fatalf("announced without Dir = %v, want nil", announced)
	}
	if res := dispatchJSON(t, bare, "POST", MachineMetricsRoute, `{}`); res.Status != 404 {
		t.Fatalf("metrics without Dir status = %d, want 404", res.Status)
	}
}

func TestMachineSamplerParsers(t *testing.T) {
	available, total := parseMeminfoText("MemTotal: 2048 kB\nMemFree: 512 kB\nMemAvailable: 1024 kB\n")
	if total == nil || *total != 2048*1024 || available == nil || *available != 1024*1024 {
		t.Fatalf("meminfo = (%v, %v), want (1048576, 2097152)", available, total)
	}
	available, _ = parseMeminfoText("MemTotal: 2048 kB\nMemFree: 512 kB\n")
	if available == nil || *available != 512*1024 {
		t.Fatalf("meminfo MemFree fallback = %v, want 524288", available)
	}
	if available, total := parseMeminfoText("nothing here\n"); available != nil || total != nil {
		t.Fatalf("meminfo empty = (%v, %v), want (nil, nil)", available, total)
	}

	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	prev, ok := parseCPUStatText("cpu  100 0 100 700 100 0 0 0 0 0\ncpu0 1 1 1 1 1 1 1 1\n", 4, at)
	if !ok || prev.total != 1000 || prev.busy != 200 {
		t.Fatalf("cpu parse = %+v ok=%v, want total 1000 busy 200", prev, ok)
	}
	current, ok := parseCPUStatText("cpu  150 0 150 900 100 0 0 0\n", 4, at.Add(2*time.Second))
	if !ok {
		t.Fatal("cpu parse current failed")
	}
	if percent := cpuPercentBetween(&prev, &current); percent == nil || *percent != 33 {
		t.Fatalf("cpu percent = %v, want 33 (100/300)", percent)
	}
	if percent := cpuPercentBetween(&prev, &prev); percent != nil {
		t.Fatalf("cpu percent flat = %v, want nil", percent)
	}
	otherCores := current
	otherCores.cores = 8
	if percent := cpuPercentBetween(&prev, &otherCores); percent != nil {
		t.Fatalf("cpu percent core change = %v, want nil", percent)
	}
	if _, ok := parseCPUStatText("cpu0 1 2 3\n", 4, at); ok {
		t.Fatal("cpu parse accepted a per-cpu-only table")
	}
}

func TestProcMachineSamplerTempRoot(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("meminfo", "MemTotal: 2048 kB\nMemAvailable: 1024 kB\n")
	write("stat", "cpu  100 0 100 700 100 0 0 0\nbtime 1700000000\n")

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	sleeps := 0
	sampler := newProcMachineSampler(dir, func() time.Time { return now })
	sampler.procRoot = dir
	sampler.cores = func() int { return 4 }
	sampler.sleep = func(time.Duration) { sleeps++ }
	sampler.statfs = func(string) (*uint64, *uint64, *uint64) {
		return machineU64(300), machineU64(700), machineU64(1000)
	}

	if percent, cores := sampler.cpuPercent(); percent != nil || cores != 4 {
		t.Fatalf("first cpuPercent = (%v, %d), want (nil, 4)", percent, cores)
	}
	if sleeps != 1 {
		t.Fatalf("first-sample sleeps = %d, want 1", sleeps)
	}
	write("stat", "cpu  150 0 150 900 100 0 0 0\nbtime 1700000000\n")
	now = now.Add(2 * time.Second)
	if percent, _ := sampler.cpuPercent(); percent == nil || *percent != 33 {
		t.Fatalf("second cpuPercent = %v, want 33", percent)
	}

	reading := sampler.Sample()
	if reading.MemoryTotalBytes == nil || *reading.MemoryTotalBytes != 2048*1024 ||
		reading.MemoryAvailableBytes == nil || *reading.MemoryAvailableBytes != 1024*1024 ||
		reading.DiskUsedBytes == nil || *reading.DiskUsedBytes != 300 ||
		reading.CPUMillicores != 4000 {
		t.Fatalf("temp-root sample = %+v", reading)
	}
}

func TestMachineDiskStatfsTempDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("statfs probe is unix-only")
	}
	used, free, total := machineDiskStatfs(t.TempDir())
	if used == nil || free == nil || total == nil {
		t.Skip("statfs unavailable for the temp dir on this host")
	}
	if *total == 0 || *used > *total || *free > *total {
		t.Fatalf("statfs = used %d free %d total %d, want sane figures", *used, *free, *total)
	}
	if used, free, total := machineDiskStatfs(filepath.Join(t.TempDir(), "missing")); used != nil || free != nil || total != nil {
		t.Fatalf("statfs missing path = (%v, %v, %v), want nulls", used, free, total)
	}
}

// TestHostResourcesRealProcParse is the one guarded real-/proc
// test: parse-only assertions over the live tables, skipped
// wherever /proc is absent or shapeless.
func TestHostResourcesRealProcParse(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("real /proc parse is linux-only")
	}
	meminfo, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		t.Skipf("/proc/meminfo unreadable: %v", err)
	}
	available, total := parseMeminfoText(string(meminfo))
	if total == nil || *total == 0 {
		t.Skip("live meminfo carried no MemTotal")
	}
	if available != nil && *available > *total {
		t.Fatalf("live meminfo available %d > total %d", *available, *total)
	}
	stat, err := os.ReadFile("/proc/stat")
	if err != nil {
		t.Skipf("/proc/stat unreadable: %v", err)
	}
	sample, ok := parseCPUStatText(string(stat), runtime.NumCPU(), time.Now())
	if !ok || sample.total == 0 || sample.busy > sample.total {
		t.Skipf("live /proc/stat did not parse as a cpu sample: %+v ok=%v", sample, ok)
	}
	if btime, ok := parseBootTimeText(string(stat)); !ok || btime == 0 {
		t.Skip("live /proc/stat carried no btime")
	}
	selfStat, err := os.ReadFile("/proc/self/stat")
	if err == nil {
		if _, ppid, _, _, ok := parseProcStatText(string(selfStat)); !ok || ppid < 0 {
			t.Fatalf("live /proc/self/stat did not parse")
		}
	}
}

// --- background-processes-v1 -----------------------------------------------

type fakeBackgroundSource struct {
	rows         []BackgroundProcessRow
	marked       map[int]bool
	cwds         map[int]string
	ports        map[int][]int
	signals      []string
	removeOnTerm map[int]bool
	onSignal     func(src *fakeBackgroundSource, pid int, sig syscall.Signal)
	unsupported  bool
}

func (f *fakeBackgroundSource) Table() BackgroundProcessTable {
	rows := make([]BackgroundProcessRow, len(f.rows))
	copy(rows, f.rows)
	return BackgroundProcessTable{Rows: rows, SelfPID: 1000, SelfUID: 1000, Supported: !f.unsupported}
}

func (f *fakeBackgroundSource) Marked(pid int) bool { return f.marked[pid] }

func (f *fakeBackgroundSource) Cwd(pid int) string { return f.cwds[pid] }

func (f *fakeBackgroundSource) ListenPorts(pids []int) map[int][]int {
	out := map[int][]int{}
	for _, pid := range pids {
		if ports, ok := f.ports[pid]; ok {
			out[pid] = ports
		}
	}
	return out
}

func (f *fakeBackgroundSource) Signal(pid int, sig syscall.Signal) bool {
	if pid <= 1 {
		return false
	}
	f.signals = append(f.signals, fmt.Sprintf("%d:%d", pid, int(sig)))
	if sig == syscall.SIGTERM && f.removeOnTerm[pid] {
		f.remove(pid)
	}
	if f.onSignal != nil {
		f.onSignal(f, pid, sig)
	}
	return true
}

func (f *fakeBackgroundSource) Alive(pid int) bool {
	for _, row := range f.rows {
		if row.PID == pid {
			return true
		}
	}
	return false
}

func (f *fakeBackgroundSource) remove(pid int) {
	kept := f.rows[:0]
	for _, row := range f.rows {
		if row.PID != pid {
			kept = append(kept, row)
		}
	}
	f.rows = kept
}

func (f *fakeBackgroundSource) setTicks(pid int, ticks uint64) {
	for i := range f.rows {
		if f.rows[i].PID == pid {
			f.rows[i].StartTicks = ticks
		}
	}
}

func bgRow(pid, ppid, uid int, command string, startedAtMS int64, ticks uint64) BackgroundProcessRow {
	return BackgroundProcessRow{
		PID: pid, PPID: ppid, UID: uid, Command: command,
		StartedAtMS: startedAtMS, StartTicks: ticks, State: "S",
	}
}

// backgroundFixtureSource is the shared fake table: two left
// roots (one orphaned to init, one to a systemd --user reaper),
// one hidden-agent root, and the look-alikes that must never
// list (unmarked orphan, foreign uid, live self descendant).
func backgroundFixtureSource() *fakeBackgroundSource {
	return &fakeBackgroundSource{
		rows: []BackgroundProcessRow{
			bgRow(1000, 1, 1000, "openbot-host", 0, 1),
			bgRow(500, 1, 1000, "/usr/lib/systemd/systemd --user", 0, 9),
			bgRow(2000, 1, 1000, "sleep 30 --token abc123", 5000, 111),
			bgRow(2001, 2000, 1000, "worker --api-key=sekret", 4000, 112),
			bgRow(2002, 500, 1000, "node server.js", 9000, 113),
			bgRow(2003, 2002, 1000, "node worker", 8000, 114),
			bgRow(2004, 1, 1000, "hidden-tool", 7000, 118),
			bgRow(3000, 1, 1000, "other-tool", 9500, 115),
			bgRow(3001, 1, 999, "foreign-tool", 9600, 116),
			bgRow(4000, 1000, 1000, "agent-shell", 9700, 117),
		},
		marked: map[int]bool{2000: true, 2002: true, 2004: true, 3001: true, 4000: true},
		cwds: map[int]string{
			2000: "/tmp/ws-a/sub",
			2002: "/elsewhere",
			2004: "/tmp/ws-hidden/work",
		},
		ports: map[int][]int{
			2000: {9000},
			2001: {9001, 9000},
			2002: {8080},
			2003: {3000, 8080},
		},
		removeOnTerm: map[int]bool{},
	}
}

func backgroundFixtureAgents() []BackgroundAgent {
	return []BackgroundAgent{
		{ID: "a-root", WorkspacePath: "/tmp/ws"},
		{ID: "a-deep", WorkspacePath: "/tmp/ws-a"},
		{ID: "a-hidden", WorkspacePath: "/tmp/ws-hidden"},
	}
}

func backgroundRouter(t *testing.T, src *fakeBackgroundSource, deps BackgroundProcessesDeps) *Router {
	t.Helper()
	deps.Source = src
	noSleep := func(time.Duration) {}
	if deps.sleep == nil {
		deps.sleep = noSleep
	}
	if deps.stopGrace == 0 {
		deps.stopGrace = time.Second
	}
	if deps.stopPoll == 0 {
		deps.stopPoll = 100 * time.Millisecond
	}
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithBackgroundProcesses(deps)
	if len(announced) != 1 || announced[0] != BackgroundProcessesCapability {
		t.Fatalf("announced = %v, want [background-processes-v1]", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithBackgroundProcesses: %v", err)
	}
	return router
}

type wireBackgroundProcess struct {
	ID        string  `json:"id"`
	PID       int     `json:"pid"`
	Command   string  `json:"command"`
	StartedAt int64   `json:"startedAt"`
	Ports     []int   `json:"ports"`
	AgentID   *string `json:"agentId"`
}

func listBackground(t *testing.T, router *Router) []wireBackgroundProcess {
	t.Helper()
	res := dispatchJSON(t, router, "POST", BackgroundProcessesListRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("background list status = %d, want 200 (%v)", res.Status, res.Body)
	}
	body := decodeMemoryBody[struct {
		Processes []wireBackgroundProcess `json:"processes"`
	}](t, res)
	if body.Processes == nil {
		t.Fatal("background list processes = null, want a list")
	}
	return body.Processes
}

func findBackground(rows []wireBackgroundProcess, pid int) *wireBackgroundProcess {
	for i := range rows {
		if rows[i].PID == pid {
			return &rows[i]
		}
	}
	return nil
}

func TestBackgroundProcessesListShape(t *testing.T) {
	src := backgroundFixtureSource()
	router := backgroundRouter(t, src, BackgroundProcessesDeps{
		ListAgents: func(context.Context) ([]BackgroundAgent, error) {
			return backgroundFixtureAgents(), nil
		},
	})
	rows := listBackground(t, router)
	if len(rows) != 3 {
		t.Fatalf("listed %d processes, want the 3 left roots (%+v)", len(rows), rows)
	}
	// Newest first: 9000 (reaper-owned), 7000 (hidden agent), 5000.
	if rows[0].PID != 2002 || rows[1].PID != 2004 || rows[2].PID != 2000 {
		t.Fatalf("order = [%d %d %d], want [2002 2004 2000]", rows[0].PID, rows[1].PID, rows[2].PID)
	}
	for _, pid := range []int{3000, 3001, 4000, 2001, 2003} {
		if findBackground(rows, pid) != nil {
			t.Errorf("pid %d must not list (unmarked/foreign/live/tree member)", pid)
		}
	}
	root := findBackground(rows, 2000)
	if root.ID != "2000:5000" || root.StartedAt != 5000 {
		t.Fatalf("root id/startedAt = %q/%d, want 2000:5000/5000", root.ID, root.StartedAt)
	}
	if strings.Contains(root.Command, "abc123") || !strings.Contains(root.Command, "--token ***") {
		t.Fatalf("root command = %q, want the token redacted", root.Command)
	}
	if fmt.Sprint(root.Ports) != "[9000 9001]" {
		t.Fatalf("root ports = %v, want the tree union [9000 9001]", root.Ports)
	}
	if root.AgentID == nil || *root.AgentID != "a-deep" {
		t.Fatalf("root agentId = %v, want longest-prefix a-deep", root.AgentID)
	}
	reaperOwned := findBackground(rows, 2002)
	if reaperOwned.ID != "2002:9000" || fmt.Sprint(reaperOwned.Ports) != "[3000 8080]" || reaperOwned.AgentID != nil {
		t.Fatalf("reaper-owned row = %+v, want 2002:9000 ports [3000 8080] agentId null", *reaperOwned)
	}
	if res := dispatchJSON(t, router, "POST", BackgroundProcessesListRoute, `{"x":1}`); res.Status != 400 {
		t.Fatalf("list with body status = %d, want 400", res.Status)
	}
}

func TestBackgroundProcessesHiddenAgentAndNoAgents(t *testing.T) {
	src := backgroundFixtureSource()
	router := backgroundRouter(t, src, BackgroundProcessesDeps{
		ListAgents: func(context.Context) ([]BackgroundAgent, error) {
			return backgroundFixtureAgents(), nil
		},
	})
	router.WithHiddenAgents(&fakeHiddenStore{hidden: map[string]hidden.Entry{
		"a-hidden": {AgentID: "a-hidden", HiddenAt: "2026-12-09T00:00:00Z"},
	}})
	rows := listBackground(t, router)
	hidden := findBackground(rows, 2004)
	if hidden == nil || hidden.AgentID != nil {
		t.Fatalf("hidden-agent row = %+v, want agentId null", hidden)
	}

	// No agent seam: every agentId is null (the Rust host shape).
	src2 := backgroundFixtureSource()
	router2 := backgroundRouter(t, src2, BackgroundProcessesDeps{})
	for _, row := range listBackground(t, router2) {
		if row.AgentID != nil {
			t.Fatalf("row %d agentId = %s without an agent seam, want null", row.PID, *row.AgentID)
		}
	}
}

func TestBackgroundProcessesCommandCap(t *testing.T) {
	src := &fakeBackgroundSource{
		rows:   []BackgroundProcessRow{bgRow(2000, 1, 1000, strings.Repeat("x", 600), 5000, 111)},
		marked: map[int]bool{2000: true},
	}
	router := backgroundRouter(t, src, BackgroundProcessesDeps{})
	rows := listBackground(t, router)
	if len(rows) != 1 || utf16Len(rows[0].Command) != BackgroundProcessCommandLimit {
		t.Fatalf("long command row = %+v, want one row at the 500-unit cap", rows)
	}
}

func TestBackgroundProcessesStopSafe(t *testing.T) {
	src := backgroundFixtureSource()
	src.removeOnTerm[2000] = true
	src.removeOnTerm[2001] = true
	router := backgroundRouter(t, src, BackgroundProcessesDeps{})

	stop := func(id string) Result {
		body, _ := json.Marshal(map[string]string{"id": id})
		return dispatchJSON(t, router, "POST", BackgroundProcessesStopRoute, string(body))
	}
	term := int(syscall.SIGTERM)
	// Unknown and foreign ids are silent no-ops (Bun parity): no
	// signal ever leaves the verified left tree.
	for _, id := range []string{"9999:1", "3000:9500", "3001:9600", "4000:9700", "1000:0", "2001:4000"} {
		if res := stop(id); res.Status != 200 {
			t.Fatalf("stop %s status = %d, want 200 no-op", id, res.Status)
		}
	}
	if len(src.signals) != 0 {
		t.Fatalf("signals after foreign stops = %v, want none", src.signals)
	}
	if res := stop("2000:5000"); res.Status != 200 {
		t.Fatalf("stop left root status = %d, want 200 (%v)", res.Status, res.Body)
	}
	want := []string{fmt.Sprintf("2000:%d", term), fmt.Sprintf("2001:%d", term)}
	if fmt.Sprint(src.signals) != fmt.Sprint(want) {
		t.Fatalf("signals = %v, want verified tree SIGTERM %v (no SIGKILL)", src.signals, want)
	}
	if !src.Alive(3000) || !src.Alive(4000) {
		t.Fatal("foreign processes must survive a left-tree stop")
	}

	// Malformed bodies are 400s and signal nothing more.
	for _, body := range []string{`{}`, `{"id":42}`, `{"id":"  "}`, `{"id":"2000:5000","extra":1}`} {
		if res := dispatchJSON(t, router, "POST", BackgroundProcessesStopRoute, body); res.Status != 400 {
			t.Errorf("stop body %s status = %d, want 400", body, res.Status)
		}
	}
	if len(src.signals) != len(want) {
		t.Fatalf("signals after malformed stops = %v, want unchanged", src.signals)
	}
}

func TestBackgroundProcessesStopEscalatesOnlyVerified(t *testing.T) {
	term := fmt.Sprintf("%d", int(syscall.SIGTERM))
	kill := fmt.Sprintf("%d", int(syscall.SIGKILL))

	src := backgroundFixtureSource()
	router := backgroundRouter(t, src, BackgroundProcessesDeps{
		stopGrace: 300 * time.Millisecond,
		stopPoll:  100 * time.Millisecond,
	})
	res := dispatchJSON(t, router, "POST", BackgroundProcessesStopRoute, `{"id":"2000:5000"}`)
	if res.Status != 200 {
		t.Fatalf("stop status = %d, want 200", res.Status)
	}
	want := []string{"2000:" + term, "2001:" + term, "2000:" + kill, "2001:" + kill}
	if fmt.Sprint(src.signals) != fmt.Sprint(want) {
		t.Fatalf("signals = %v, want TERM then verified KILL %v", src.signals, want)
	}

	// A pid recycled during the grace (starttime changed) is
	// never SIGKILLed: only the still-verified root is.
	src2 := backgroundFixtureSource()
	src2.onSignal = func(s *fakeBackgroundSource, pid int, sig syscall.Signal) {
		if pid == 2001 && sig == syscall.SIGTERM {
			s.setTicks(2001, 999)
		}
	}
	router2 := backgroundRouter(t, src2, BackgroundProcessesDeps{
		stopGrace: 300 * time.Millisecond,
		stopPoll:  100 * time.Millisecond,
	})
	res = dispatchJSON(t, router2, "POST", BackgroundProcessesStopRoute, `{"id":"2000:5000"}`)
	if res.Status != 200 {
		t.Fatalf("recycle stop status = %d, want 200", res.Status)
	}
	want2 := []string{"2000:" + term, "2001:" + term, "2000:" + kill}
	if fmt.Sprint(src2.signals) != fmt.Sprint(want2) {
		t.Fatalf("signals = %v, want %v (recycled pid spared)", src2.signals, want2)
	}
}

func TestBackgroundProcessesUnsupportedAndGate(t *testing.T) {
	src := backgroundFixtureSource()
	src.unsupported = true
	router := backgroundRouter(t, src, BackgroundProcessesDeps{})
	res := dispatchJSON(t, router, "POST", BackgroundProcessesListRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("unsupported list status = %d, want 200", res.Status)
	}
	text, _ := json.Marshal(res.Body)
	if !strings.Contains(string(text), `"processes":null`) {
		t.Fatalf("unsupported list = %s, want processes null", text)
	}
	if res := dispatchJSON(t, router, "POST", BackgroundProcessesStopRoute, `{"id":"2000:5000"}`); res.Status != 200 || len(src.signals) != 0 {
		t.Fatalf("unsupported stop = %d signals %v, want 200 no-op", res.Status, src.signals)
	}

	src2 := backgroundFixtureSource()
	router2 := backgroundRouter(t, src2, BackgroundProcessesDeps{})
	ctx := context.Background()
	res = router2.DispatchPeer(ctx, "POST", BackgroundProcessesListRoute, memberPeer("member"), json.RawMessage(`{}`))
	if res.Status != 403 {
		t.Fatalf("member list status = %d, want 403", res.Status)
	}
	res = router2.DispatchPeer(ctx, "POST", BackgroundProcessesStopRoute, memberPeer("member"), json.RawMessage(`{"id":"2000:5000"}`))
	if res.Status != 403 || len(src2.signals) != 0 {
		t.Fatalf("member stop status = %d signals %v, want 403 silent", res.Status, src2.signals)
	}
}

func TestBackgroundProcessParsersAndRedaction(t *testing.T) {
	// /proc stat with a comm carrying spaces and parentheses.
	tail := make([]string, 21)
	for i := range tail {
		tail[i] = "0"
	}
	tail[0] = "S"
	tail[1] = "1"
	tail[19] = "987654"
	line := "1234 (my proc (x)) " + strings.Join(tail, " ") + "\n"
	state, ppid, ticks, comm, ok := parseProcStatText(line)
	if !ok || state != "S" || ppid != 1 || ticks != 987654 || comm != "my proc (x)" {
		t.Fatalf("stat parse = %q/%d/%d/%q ok=%v", state, ppid, ticks, comm, ok)
	}
	if _, _, _, _, ok := parseProcStatText("no parens here"); ok {
		t.Fatal("stat parse accepted garbage")
	}
	if btime, ok := parseBootTimeText("cpu 1\nbtime 1700000000\n"); !ok || btime != 1700000000 {
		t.Fatalf("btime = %d ok=%v", btime, ok)
	}
	if uid, ok := parseProcStatusUID("Name:\tx\nUid:\t1000\t1000\t1000\t1000\n"); !ok || uid != 1000 {
		t.Fatalf("uid = %d ok=%v", uid, ok)
	}
	if got := procCmdlineText([]byte("sleep\x0030\x00")); got != "sleep 30" {
		t.Fatalf("cmdline = %q, want %q", got, "sleep 30")
	}
	if got := procStartedAtMS(1700000000, 250, true); got != 1700000002500 {
		t.Fatalf("startedAtMS = %d, want 1700000002500", got)
	}
	if socketInode("socket:[4242]") != "4242" || socketInode("/dev/null") != "" {
		t.Fatal("socketInode mismatch")
	}

	listenLine := func(local, st, inode string) string {
		return strings.Join([]string{"0:", local, "00000000:0000", st, "00000000:00000000", "00:00000000", "00000000", "1000", "0", inode}, " ")
	}
	table := "sl local_address rem_address st tx_queue rx_queue tr tm->when retrnsmt uid timeout inode\n" +
		listenLine("0100007F:1F90", "0A", "424242") + "\n" +
		listenLine("0100007F:0050", "01", "999") + "\n" +
		listenLine("0100007F:ZZZZ", "0A", "111") + "\n"
	ports := parseListenPortsText(table)
	if ports["424242"] != 8080 || len(ports) != 1 {
		t.Fatalf("listen ports = %v, want only inode 424242 -> 8080", ports)
	}

	cases := []struct{ in, want string }{
		{"sleep 30 --token abc123", "sleep 30 --token ***"},
		{"node --api-key=sekret --port 3000", "node --api-key=*** --port 3000"},
		{"env API_KEY=xyz PASSWORD=hunter2 run", "env API_KEY=*** PASSWORD=*** run"},
		{"curl -H Authorization: Bearer tok123 https://user:pw@example.test/x", "curl -H Authorization: Bearer *** https://user:***@example.test/x"},
		{"plain command --port 8080", "plain command --port 8080"},
	}
	for _, tc := range cases {
		if got := redactBackgroundCommand(tc.in); got != tc.want {
			t.Errorf("redact(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// --- local-servers-v1 (read-only) ------------------------------------------

type wireLocalServers struct {
	Servers []struct {
		ServerID  string `json:"serverId"`
		Name      string `json:"name"`
		Published bool   `json:"published"`
	} `json:"servers"`
	Limit int `json:"limit"`
}

func writeLocalServersRegistry(t *testing.T, dir, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, localServersRegistryFileName), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLocalServersRegistryList(t *testing.T) {
	dir := t.TempDir()
	longName := strings.Repeat("n", 150)
	writeLocalServersRegistry(t, dir, fmt.Sprintf(`{
		"version": 1,
		"servers": [
			{"id":"aaaaaaaa-1111-4111-8111-111111111111","name":"Casa","createdAt":"2026-01-01T00:00:00.000Z","encryptedSecret":"should-not-leak","serverId":"srv-1","fingerprint":"fp","publicKey":"pk"},
			{"id":"bbbbbbbb-2222-4222-8222-222222222222","name":"Pending","createdAt":"2026-01-01T00:00:00.000Z","encryptedSecret":"x","serverId":null,"fingerprint":null,"publicKey":null},
			{"id":"cccccccc-3333-4333-8333-333333333333","name":%q,"createdAt":"2026-01-01T00:00:00.000Z","encryptedSecret":"y","serverId":"srv-2","fingerprint":null,"publicKey":null}
		]
	}`, longName))

	router := NewRouter(newFakeStore(), "test")
	if announced := router.WithLocalServers(LocalServersDeps{Dir: dir}); announced != nil {
		t.Fatalf("local-servers announced = %v, want nil (no supervision producer)", announced)
	}
	if hostCapabilityAnnounced(router, LocalServersCapability) {
		t.Fatal("local-servers-v1 announced without create/delete producers")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	res := dispatchJSON(t, router, "POST", LocalServersListRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d, want 200 (%v)", res.Status, res.Body)
	}
	text, _ := json.Marshal(res.Body)
	if strings.Contains(string(text), "should-not-leak") || strings.Contains(string(text), "encryptedSecret") {
		t.Fatalf("list wire leaks registry secrets: %s", text)
	}
	got := decodeMemoryBody[wireLocalServers](t, res)
	if got.Limit != LocalServerLimit || len(got.Servers) != 2 {
		t.Fatalf("list = %+v, want limit 5 and the 2 registered servers", got)
	}
	if got.Servers[0].ServerID != "srv-1" || got.Servers[0].Name != "Casa" || got.Servers[0].Published {
		t.Fatalf("first server = %+v, want srv-1 Casa unpublished", got.Servers[0])
	}
	if utf16Len(got.Servers[1].Name) != localServerNameMax {
		t.Fatalf("long name kept %d units, want capped at %d", utf16Len(got.Servers[1].Name), localServerNameMax)
	}
}

func TestLocalServersHonestEmptyAndSeam(t *testing.T) {
	// No registry file: the honest empty list.
	router := NewRouter(newFakeStore(), "test")
	router.WithLocalServers(LocalServersDeps{Dir: t.TempDir()})
	res := dispatchJSON(t, router, "POST", LocalServersListRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("empty list status = %d, want 200", res.Status)
	}
	text, _ := json.Marshal(res.Body)
	if !strings.Contains(string(text), `"servers":[]`) {
		t.Fatalf("empty list = %s, want servers []", text)
	}

	// Corrupt registry: still the honest empty list, never a guess.
	dir := t.TempDir()
	writeLocalServersRegistry(t, dir, "{nope")
	router2 := NewRouter(newFakeStore(), "test")
	router2.WithLocalServers(LocalServersDeps{Dir: dir})
	if res := dispatchJSON(t, router2, "POST", LocalServersListRoute, `{}`); res.Status != 200 {
		t.Fatalf("corrupt list status = %d, want 200", res.Status)
	}

	// The seam replaces the file reader; sanitizing drops junk
	// and dedupes.
	router3 := NewRouter(newFakeStore(), "test")
	router3.WithLocalServers(LocalServersDeps{
		List: func(context.Context) ([]LocalServerListing, error) {
			return []LocalServerListing{
				{ServerID: "srv-1", Name: "One", Published: true},
				{ServerID: "srv-1", Name: "Dupe"},
				{ServerID: "  ", Name: "Blank"},
				{ServerID: "srv-2", Name: " "},
				{ServerID: strings.Repeat("s", 129), Name: "Long"},
				{ServerID: "srv-3", Name: "Three"},
			}, nil
		},
	})
	res = dispatchJSON(t, router3, "POST", LocalServersListRoute, `{}`)
	got := decodeMemoryBody[wireLocalServers](t, res)
	if len(got.Servers) != 2 || got.Servers[0].ServerID != "srv-1" || !got.Servers[0].Published ||
		got.Servers[1].ServerID != "srv-3" {
		t.Fatalf("seam list = %+v, want sanitized [srv-1 srv-3]", got.Servers)
	}
	if res := dispatchJSON(t, router3, "POST", LocalServersListRoute, `{"x":1}`); res.Status != 400 {
		t.Fatalf("list with body status = %d, want 400", res.Status)
	}
	// Create/delete are not served (no supervision producer).
	for _, path := range []string{"/v1/admin/host/local-servers/create", "/v1/admin/host/local-servers/delete"} {
		if res := dispatchJSON(t, router3, "POST", path, `{}`); res.Status != 404 {
			t.Errorf("%s status = %d, want 404 (deferred)", path, res.Status)
		}
	}
}

func TestLocalServersOwnerGate(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	router.WithLocalServers(LocalServersDeps{Dir: t.TempDir()})
	ctx := context.Background()

	res := router.DispatchPeer(ctx, "POST", LocalServersListRoute, memberPeer("member"), json.RawMessage(`{}`))
	if res.Status != 403 {
		t.Fatalf("member status = %d, want 403", res.Status)
	}
	// An admin who is not the owner reaches the handler's
	// requireOwner gate (Bun parity).
	res = router.DispatchPeer(ctx, "POST", LocalServersListRoute, memberPeer("admin"), json.RawMessage(`{}`))
	if res.Status != 403 {
		t.Fatalf("admin status = %d, want 403 owner gate", res.Status)
	}
	code := decodeMemoryBody[struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}](t, res)
	if code.Error.Code != "owner_required" {
		t.Fatalf("admin error code = %q, want owner_required", code.Error.Code)
	}
	res = router.DispatchPeer(ctx, "POST", LocalServersListRoute, memberPeer("owner"), json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("owner status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if res := dispatchJSON(t, router, "POST", LocalServersListRoute, `{}`); res.Status != 200 {
		t.Fatalf("local status = %d, want 200", res.Status)
	}
}
