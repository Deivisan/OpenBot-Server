// Machine resources (machine-resources-v1, inventory §6 admin/host
// lane L3): the host-machine metrics snapshot and alert thresholds.
//
// Wire contract (team-protocol/machine-resources-v1.ts +
// ipc-machine-resources.ts):
//   - POST /v1/admin/host/machine/metrics {} ->
//     {diskUsedBytes, diskFreeBytes, diskTotalBytes,
//     memoryAvailableBytes, memoryTotalBytes, cpuPercent} (nullable
//     counts), {cpuMillicores, checkedAt} (required). cpuPercent is
//     0..100 when set.
//   - POST /v1/admin/host/machine/alerts {} ->
//     {diskPercent, memoryPercent, cpuPercent (levels 50..99),
//     responsibleMemberId (identifier|null)}.
//   - POST /v1/admin/host/machine/alerts/update {same} -> same.
//
// Producers (Bun machine-metrics.ts MachineMetricsSampler +
// machine-alerts.ts MachineAlertPreferenceStore):
//   - memory: /proc/meminfo MemTotal/MemAvailable (MemFree stands in
//     when MemAvailable is absent, the Rust hostinfo.rs fallback;
//     the existing Go monitor in internal/host reads the same two
//     fields the same way). A group that cannot be read serves
//     nulls, like Bun.
//   - disk: syscall.Statfs over the data path (Bun statfs), used =
//     (blocks-bfree)*bsize, free = bavail*bsize, total =
//     blocks*bsize; a reading with any value past the JS safe
//     integer is dropped whole, like Bun.
//   - cpu: the aggregate `cpu` line of /proc/stat, busy = total -
//     idle - iowait over the first eight fields, percent = the
//     busy/total delta between two samples at least 1 s apart
//     (Bun CPU_FIRST_SAMPLE_MS: the first read samples, waits 1 s
//     and samples again; cores from runtime.NumCPU, the Go monitor
//     precedent in internal/host — Bun's cgroup-quota core count
//     is not applied here). cpuMillicores is cores*1000 always.
//   - alerts: the Bun preference file
//     openbot-machine-alerts-v1.json {version:1, ...settings} in
//     userData. Load is whole-or-default (Bun decodeMachineAlert-
//     Settings rejects the whole file): defaults 90/90/95/null.
//     Update validates levels 50..99 (MACHINE_ALERT_LEVEL_MIN/MAX)
//     and the responsible member through CanBeResponsible (Bun
//     canBeResponsible: null, or a non-disabled member who can
//     administer the server). With no member seam wired only null
//     is accepted — the Bun answer for a roster with no eligible
//     member.
//
// Announce policy (announce only with producer + test):
// machine-resources-v1 is announced when WithHostResources
// attaches (Dir set): the sampler (real /proc by default, a fake
// in tests) and the alerts store are the complete route
// producers. The Bun MachineAlertMonitor (the 60 s check loop
// emitting `machine-alert` events, 24 h repeat, CPU five-reading
// rule) is NOT ported in this lane: the routes serve the snapshot
// and persist the thresholds, no alert events fire. That event
// producer is a coordinator follow-up (daemon ticker + bridge
// broadcast, the OnHostTurnLimitsChanged pattern); the settings
// round-trip honestly until it lands.
//
// Deferred from §6 in this lane (documented, no routes):
//   - hosted-sites-v1: the Bun list is the central-auth remote
//     sites service (HostedSiteDesktopService over request-
//     Authorized /v1/sites), not local state; this host has no
//     sites client or registry seam, so there is no honest read
//     producer to serve. Delete stays out with it.
//   - host-personality-v1: the preference itself is trivial
//     ({responseStyle: natural|classic} in
//     openbot-server-personality-v1.json), but its Bun consumers
//     are the developer-instructions prompt builder
//     (openBotOpeningPersonality) and the claude turn-style
//     reminder; the Go prompt pipeline has neither (acp
//     session/new carries only cwd+mcpServers and turns send raw
//     text), so a stored preference would be a dead setting.
//     Deferred until a prompt consumer exists in Go.
//
// Admin gating mirrors Bun requireAdmin on every route (the
// Route.Admin flag).
package teamapi

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Capability name and routes (machine-resources-v1.ts).
const (
	MachineResourcesCapability = "machine-resources-v1"

	MachineMetricsRoute      = "/v1/admin/host/machine/metrics"
	MachineAlertsRoute       = "/v1/admin/host/machine/alerts"
	MachineAlertsUpdateRoute = "/v1/admin/host/machine/alerts/update"
)

// Alert level bounds and defaults (machine-resources-v1.ts
// MACHINE_ALERT_LEVEL_MIN/MAX, ipc-machine-resources.ts
// DEFAULT_MACHINE_ALERT_SETTINGS).
const (
	MachineAlertLevelMin = 50
	MachineAlertLevelMax = 99

	MachineAlertDefaultDiskPercent   = 90
	MachineAlertDefaultMemoryPercent = 90
	MachineAlertDefaultCPUPercent    = 95
)

// machineAlertsPreferenceFile is the Bun preference file
// (machine-alerts.ts MACHINE_ALERTS_PREFERENCE_FILE).
const machineAlertsPreferenceFile = "openbot-machine-alerts-v1.json"

// maxSafeCount is the JS safe-integer ceiling the wire counts must
// fit (Number.MAX_SAFE_INTEGER); larger readings serve null.
const maxSafeCount = uint64(1)<<53 - 1

// MachineAlertSettings is the alerts snapshot (wire levels are
// percents in MachineAlertLevelMin..MachineAlertLevelMax).
type MachineAlertSettings struct {
	DiskPercent         int
	MemoryPercent       int
	CPUPercent          int
	ResponsibleMemberID *string
}

// DefaultMachineAlertSettings is the Bun default snapshot.
func DefaultMachineAlertSettings() MachineAlertSettings {
	return MachineAlertSettings{
		DiskPercent:   MachineAlertDefaultDiskPercent,
		MemoryPercent: MachineAlertDefaultMemoryPercent,
		CPUPercent:    MachineAlertDefaultCPUPercent,
	}
}

// ValidMachineAlertLevel reports whether level is an accepted
// alert threshold (50..99).
func ValidMachineAlertLevel(level int) bool {
	return level >= MachineAlertLevelMin && level <= MachineAlertLevelMax
}

// MachineMetrics is one sampler reading in wire shape. The byte
// fields and CPUPercent are nullable (nil = unmeasured); the
// client codec rejects values outside count / 0..100, which the
// handler sanitizes before serving.
type MachineMetrics struct {
	DiskUsedBytes        *uint64
	DiskFreeBytes        *uint64
	DiskTotalBytes       *uint64
	MemoryAvailableBytes *uint64
	MemoryTotalBytes     *uint64
	CPUPercent           *int
	CPUMillicores        uint64
	CheckedAt            string
}

// MachineSampler is the metrics producer seam: Sample returns one
// snapshot. The production sampler reads /proc + statfs; tests
// inject a fake with deterministic numbers.
type MachineSampler interface {
	Sample() MachineMetrics
}

// MachineResourcesDeps is everything the machine-resources routes
// need. Dir is userData (the alerts preference file lives there
// under its Bun name); with an empty Dir the attach is a no-op.
// DiskPath is the statfs target (default Dir). Sampler, when set,
// replaces the real /proc sampler. CanBeResponsible, when set,
// decides whether memberID may be stored as the alert
// responsible (Bun canBeResponsible); nil accepts only null. Now,
// when set, stamps checkedAt on the real sampler and on the
// sanitizer fallback.
type MachineResourcesDeps struct {
	Dir              string
	DiskPath         string
	Sampler          MachineSampler
	CanBeResponsible func(memberID string) bool
	Now              func() time.Time
}

// WithHostResources appends the machine-resources routes and
// announces machine-resources-v1 (see the announce policy in the
// file header). Call it once at startup; with no Dir it is a
// no-op. It returns the capability names it announced, for the
// daemon to log.
func (r *Router) WithHostResources(deps MachineResourcesDeps) []string {
	if deps.Dir == "" {
		return nil
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	sampler := deps.Sampler
	if sampler == nil {
		diskPath := deps.DiskPath
		if diskPath == "" {
			diskPath = deps.Dir
		}
		sampler = newProcMachineSampler(diskPath, now)
	}
	svc := &machineResourcesService{
		deps: deps,
		now:  now,
		alerts: &MachineAlertsStore{
			Path: filepath.Join(deps.Dir, machineAlertsPreferenceFile),
		},
		sampler: sampler,
	}
	routes := []Route{
		{Method: "POST", Pattern: MachineMetricsRoute, Capability: MachineResourcesCapability, Handler: svc.metrics, Admin: true},
		{Method: "POST", Pattern: MachineAlertsRoute, Capability: MachineResourcesCapability, Handler: svc.alertsGet, Admin: true},
		{Method: "POST", Pattern: MachineAlertsUpdateRoute, Capability: MachineResourcesCapability, Handler: svc.alertsUpdate, Admin: true},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(MachineResourcesCapability, routeRefsOf(routes))
	r.setAnnouncedLocked(MachineResourcesCapability)
	return []string{MachineResourcesCapability}
}

type machineResourcesService struct {
	deps    MachineResourcesDeps
	now     func() time.Time
	alerts  *MachineAlertsStore
	sampler MachineSampler
}

// metrics serves POST /v1/admin/host/machine/metrics -> the
// sanitized sampler snapshot.
func (s *machineResourcesService) metrics(_ context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: machineMetricsWire(s.sampler.Sample(), s.now)}, nil
}

// alertsGet serves POST /v1/admin/host/machine/alerts -> the
// stored settings (defaults when unset).
func (s *machineResourcesService) alertsGet(_ context.Context, req Request) (Result, error) {
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: machineAlertSettingsWire(s.alerts.Load())}, nil
}

// alertsUpdate serves POST /v1/admin/host/machine/alerts/update
// {diskPercent, memoryPercent, cpuPercent, responsibleMemberId}
// -> the new settings. Shape and level validation first (400),
// then the responsible-member gate (Bun canBeResponsible), then
// the persist.
func (s *machineResourcesService) alertsUpdate(_ context.Context, req Request) (Result, error) {
	raw, err := decodeExactBody(req.Body, "diskPercent", "memoryPercent", "cpuPercent", "responsibleMemberId")
	if err != nil {
		return Result{}, err
	}
	settings, err := decodeMachineAlertSettings(raw)
	if err != nil {
		return Result{}, err
	}
	if settings.ResponsibleMemberID != nil &&
		(s.deps.CanBeResponsible == nil || !s.deps.CanBeResponsible(*settings.ResponsibleMemberID)) {
		return Result{}, errInvalid("responsibleMemberId is invalid")
	}
	if err := s.alerts.Set(settings); err != nil {
		return Result{}, err
	}
	return Result{Status: http.StatusOK, Body: machineAlertSettingsWire(settings)}, nil
}

// decodeMachineAlertSettings decodes the four-field update body:
// levels are required integers in 50..99, responsibleMemberId is
// null or a non-blank identifier of at most 128 UTF-16 units.
// Every failure is the one Bun settings error (400).
func decodeMachineAlertSettings(raw map[string]json.RawMessage) (MachineAlertSettings, error) {
	invalid := func() (MachineAlertSettings, error) {
		return MachineAlertSettings{}, errInvalid("Machine alert settings are invalid.")
	}
	disk, err := decodeMachineAlertLevel(raw["diskPercent"])
	if err != nil {
		return invalid()
	}
	memory, err := decodeMachineAlertLevel(raw["memoryPercent"])
	if err != nil {
		return invalid()
	}
	cpu, err := decodeMachineAlertLevel(raw["cpuPercent"])
	if err != nil {
		return invalid()
	}
	settings := MachineAlertSettings{DiskPercent: disk, MemoryPercent: memory, CPUPercent: cpu}
	if string(raw["responsibleMemberId"]) != "null" {
		id, err := decodeRawString(raw, "responsibleMemberId")
		if err != nil || strings.TrimSpace(id) == "" || utf16Len(id) > 128 {
			return invalid()
		}
		settings.ResponsibleMemberID = &id
	}
	return settings, nil
}

// decodeMachineAlertLevel decodes one required level field: a
// JSON number integral in MachineAlertLevelMin..Max.
func decodeMachineAlertLevel(encoded json.RawMessage) (int, error) {
	var n float64
	if err := json.Unmarshal(encoded, &n); err != nil {
		return 0, errInvalid("Machine alert settings are invalid.")
	}
	if n != math.Trunc(n) || !ValidMachineAlertLevel(int(n)) {
		return 0, errInvalid("Machine alert settings are invalid.")
	}
	return int(n), nil
}

// machineAlertSettingsWire renders the alerts snapshot.
func machineAlertSettingsWire(s MachineAlertSettings) map[string]any {
	var responsible any
	if s.ResponsibleMemberID != nil {
		responsible = *s.ResponsibleMemberID
	}
	return map[string]any{
		"diskPercent":         s.DiskPercent,
		"memoryPercent":       s.MemoryPercent,
		"cpuPercent":          s.CPUPercent,
		"responsibleMemberId": responsible,
	}
}

// machineMetricsWire sanitizes one sampler reading into the wire
// shape: nullable counts past the JS safe integer drop to null,
// cpuPercent outside 0..100 drops to null, cpuMillicores clamps
// to the safe ceiling, and a missing/overlong checkedAt restamps
// with now (Bun toISOString form).
func machineMetricsWire(m MachineMetrics, now func() time.Time) map[string]any {
	checkedAt := m.CheckedAt
	if checkedAt == "" || utf16Len(checkedAt) > 64 {
		checkedAt = machineCheckedAt(now())
	}
	var cpuPercent any
	if m.CPUPercent != nil && *m.CPUPercent >= 0 && *m.CPUPercent <= 100 {
		cpuPercent = *m.CPUPercent
	}
	millicores := m.CPUMillicores
	if millicores > maxSafeCount {
		millicores = maxSafeCount
	}
	return map[string]any{
		"diskUsedBytes":        nullableMachineCount(m.DiskUsedBytes),
		"diskFreeBytes":        nullableMachineCount(m.DiskFreeBytes),
		"diskTotalBytes":       nullableMachineCount(m.DiskTotalBytes),
		"memoryAvailableBytes": nullableMachineCount(m.MemoryAvailableBytes),
		"memoryTotalBytes":     nullableMachineCount(m.MemoryTotalBytes),
		"cpuPercent":           cpuPercent,
		"cpuMillicores":        millicores,
		"checkedAt":            checkedAt,
	}
}

func nullableMachineCount(value *uint64) any {
	if value == nil || *value > maxSafeCount {
		return nil
	}
	return *value
}

// machineCheckedAt renders the Bun toISOString stamp
// (millisecond precision, trailing Z, host-local clock read as
// UTC) — at most 24 chars, inside the codec's string(64).
func machineCheckedAt(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000") + "Z"
}

// --- alerts preference store (openbot-machine-alerts-v1.json) ---

// MachineAlertsStore is the machine-alerts preference file
// (machine-alerts.ts). Load reads on demand: a missing, corrupt,
// wrong-version or invalid file reads as the defaults, whole
// (the Bun store decode is all-or-nothing).
type MachineAlertsStore struct {
	Path string
}

type machineAlertsFile struct {
	Version             int     `json:"version"`
	DiskPercent         int     `json:"diskPercent"`
	MemoryPercent       int     `json:"memoryPercent"`
	CPUPercent          int     `json:"cpuPercent"`
	ResponsibleMemberID *string `json:"responsibleMemberId"`
}

// Load returns the stored settings, or the defaults when the file
// is unusable in any part.
func (s *MachineAlertsStore) Load() MachineAlertSettings {
	var raw map[string]json.RawMessage
	if err := store.ReadJSON(s.Path, &raw); err != nil {
		return DefaultMachineAlertSettings()
	}
	var version int
	if err := json.Unmarshal(raw["version"], &version); err != nil || version != 1 {
		return DefaultMachineAlertSettings()
	}
	disk, err1 := decodeMachineAlertLevel(raw["diskPercent"])
	memory, err2 := decodeMachineAlertLevel(raw["memoryPercent"])
	cpu, err3 := decodeMachineAlertLevel(raw["cpuPercent"])
	if err1 != nil || err2 != nil || err3 != nil {
		return DefaultMachineAlertSettings()
	}
	settings := MachineAlertSettings{DiskPercent: disk, MemoryPercent: memory, CPUPercent: cpu}
	if encoded, ok := raw["responsibleMemberId"]; ok && string(encoded) != "null" {
		id, err := decodeRawString(raw, "responsibleMemberId")
		if err != nil || strings.TrimSpace(id) == "" || utf16Len(id) > 128 {
			return DefaultMachineAlertSettings()
		}
		settings.ResponsibleMemberID = &id
	}
	return settings
}

// Set persists validated settings.
func (s *MachineAlertsStore) Set(settings MachineAlertSettings) error {
	if !ValidMachineAlertLevel(settings.DiskPercent) ||
		!ValidMachineAlertLevel(settings.MemoryPercent) ||
		!ValidMachineAlertLevel(settings.CPUPercent) {
		return errInvalid("Machine alert settings are invalid.")
	}
	if settings.ResponsibleMemberID != nil &&
		(strings.TrimSpace(*settings.ResponsibleMemberID) == "" || utf16Len(*settings.ResponsibleMemberID) > 128) {
		return errInvalid("Machine alert settings are invalid.")
	}
	return store.WriteJSONAtomic(s.Path, machineAlertsFile{
		Version:             1,
		DiskPercent:         settings.DiskPercent,
		MemoryPercent:       settings.MemoryPercent,
		CPUPercent:          settings.CPUPercent,
		ResponsibleMemberID: settings.ResponsibleMemberID,
	}, 0o644)
}

// --- real /proc sampler -------------------------------------------

// cpuSample is one aggregate /proc/stat reading.
type cpuSample struct {
	at    time.Time
	busy  uint64
	total uint64
	cores int
}

// procMachineSampler is the production MachineSampler: /proc
// meminfo + stat for memory/cpu, syscall.Statfs for disk. The
// procRoot, cores, sleep and statfs fields are test seams;
// production leaves them at /proc, runtime.NumCPU, time.Sleep
// and the real statfs.
type procMachineSampler struct {
	diskPath string
	procRoot string
	now      func() time.Time
	cores    func() int
	sleep    func(time.Duration)
	statfs   func(path string) (used, free, total *uint64)

	mu   sync.Mutex
	prev *cpuSample
}

func newProcMachineSampler(diskPath string, now func() time.Time) *procMachineSampler {
	return &procMachineSampler{
		diskPath: diskPath,
		procRoot: "/proc",
		now:      now,
		cores:    runtime.NumCPU,
		sleep:    time.Sleep,
		statfs:   machineDiskStatfs,
	}
}

// Sample reads one snapshot. Each group degrades independently
// to nulls (the Bun sampler does the same), except
// cpuMillicores/checkedAt which always answer.
func (s *procMachineSampler) Sample() MachineMetrics {
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	reading := MachineMetrics{CheckedAt: machineCheckedAt(now())}
	if data, err := os.ReadFile(filepath.Join(s.procRoot, "meminfo")); err == nil {
		reading.MemoryAvailableBytes, reading.MemoryTotalBytes = parseMeminfoText(string(data))
	}
	statfs := s.statfs
	if statfs == nil {
		statfs = machineDiskStatfs
	}
	reading.DiskUsedBytes, reading.DiskFreeBytes, reading.DiskTotalBytes = statfs(s.diskPath)
	percent, cores := s.cpuPercent()
	reading.CPUPercent = percent
	reading.CPUMillicores = uint64(cores) * 1000
	return reading
}

// cpuPercent mirrors Bun MachineMetricsSampler.#cpu: with no
// usable previous sample (none, younger than the 1 s minimum
// gap, or a changed core count) it takes one, waits the gap and
// samples again. The mutex serializes samples (and the one
// possible 1 s wait) so concurrent reads never interleave a
// delta.
func (s *procMachineSampler) cpuPercent() (*int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.readCPUSample()
	if !ok {
		s.prev = nil
		return nil, s.coreCount()
	}
	previous := s.prev
	if previous == nil || current.cores != previous.cores ||
		current.at.Sub(previous.at) < time.Second {
		first := current
		s.sleep(time.Second)
		next, ok := s.readCPUSample()
		if !ok {
			s.prev = &first
			return nil, first.cores
		}
		s.prev = &next
		return cpuPercentBetween(&first, &next), next.cores
	}
	s.prev = &current
	return cpuPercentBetween(previous, &current), current.cores
}

func (s *procMachineSampler) coreCount() int {
	cores := 1
	if s.cores != nil {
		cores = s.cores()
	}
	if cores < 1 {
		cores = 1
	}
	return cores
}

func (s *procMachineSampler) readCPUSample() (cpuSample, bool) {
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	data, err := os.ReadFile(filepath.Join(s.procRoot, "stat"))
	if err != nil {
		return cpuSample{}, false
	}
	return parseCPUStatText(string(data), s.coreCount(), now())
}

// parseMeminfoText reads MemAvailable (MemFree fallback) and
// MemTotal from /proc/meminfo text, in bytes. A missing or zero
// total reads as nil (the codec's memory pair is nullable).
func parseMeminfoText(text string) (available, total *uint64) {
	var availKB, totalKB, freeKB uint64
	for _, line := range strings.Split(text, "\n") {
		switch {
		case strings.HasPrefix(line, "MemAvailable:"):
			availKB = meminfoFirstKB(line)
		case strings.HasPrefix(line, "MemTotal:"):
			totalKB = meminfoFirstKB(line)
		case strings.HasPrefix(line, "MemFree:"):
			freeKB = meminfoFirstKB(line)
		}
	}
	if availKB == 0 {
		availKB = freeKB
	}
	// Saturate past the wire ceiling instead of wrapping: the
	// sanitizer drops values over maxSafeCount to null, which a
	// wrapped product would silently defeat.
	if availKB > 0 {
		value := availKB * 1024
		if availKB > maxSafeCount/1024 {
			value = maxSafeCount + 1
		}
		available = &value
	}
	if totalKB > 0 {
		value := totalKB * 1024
		if totalKB > maxSafeCount/1024 {
			value = maxSafeCount + 1
		}
		total = &value
	}
	return available, total
}

func meminfoFirstKB(line string) uint64 {
	rest := line[strings.IndexByte(line, ':')+1:]
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return 0
	}
	value, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return 0
	}
	return value
}

// parseCPUStatText reads the aggregate `cpu` line: busy excludes
// idle+iowait over the first eight fields (user nice system idle
// iowait irq softirq steal).
func parseCPUStatText(text string, cores int, at time.Time) (cpuSample, bool) {
	if cores < 1 {
		cores = 1
	}
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)[1:]
		if len(fields) < 8 {
			return cpuSample{}, false
		}
		var values [8]uint64
		var total uint64
		for i := 0; i < 8; i++ {
			value, err := strconv.ParseUint(fields[i], 10, 64)
			if err != nil {
				return cpuSample{}, false
			}
			values[i] = value
			next := total + value
			if next < total {
				return cpuSample{}, false
			}
			total = next
		}
		idle := values[3] + values[4]
		if idle > total {
			return cpuSample{}, false
		}
		return cpuSample{at: at, busy: total - idle, total: total, cores: cores}, true
	}
	return cpuSample{}, false
}

// cpuPercentBetween is the Bun delta percent: round(clamp(busy
// delta / total delta) * 100), nil when the total did not move
// or the core count changed under it.
func cpuPercentBetween(previous, current *cpuSample) *int {
	if previous == nil || current == nil || previous.cores != current.cores {
		return nil
	}
	if current.total <= previous.total {
		return nil
	}
	totalDelta := current.total - previous.total
	busyDelta := uint64(0)
	if current.busy > previous.busy {
		busyDelta = current.busy - previous.busy
	}
	ratio := float64(busyDelta) / float64(totalDelta)
	if ratio < 0 {
		ratio = 0
	}
	if ratio > 1 {
		ratio = 1
	}
	percent := int(math.Round(ratio * 100))
	return &percent
}

// machineDiskStatfs reads the disk group for one path:
// used = (blocks-bfree)*bsize, free = bavail*bsize, total =
// blocks*bsize (Bun statfs). Any failure or overflow past the
// JS safe integer drops the whole group to nulls.
func machineDiskStatfs(path string) (used, free, total *uint64) {
	if path == "" {
		return nil, nil, nil
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return nil, nil, nil
	}
	product := func(blocks uint64) *uint64 {
		if stat.Bsize == 0 || blocks > maxSafeCount/uint64(stat.Bsize) {
			return nil
		}
		value := blocks * uint64(stat.Bsize)
		return &value
	}
	free = product(uint64(stat.Bavail))
	total = product(uint64(stat.Blocks))
	if free == nil || total == nil || uint64(stat.Bfree) > uint64(stat.Blocks) {
		return nil, nil, nil
	}
	used = product(uint64(stat.Blocks) - uint64(stat.Bfree))
	if used == nil {
		return nil, nil, nil
	}
	return used, free, total
}
