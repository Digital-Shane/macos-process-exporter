package process

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/process"
)

type Scanner struct {
	includeNames        map[string]struct{}
	excludeNames        map[string]struct{}
	includePIDs         map[int32]struct{}
	includeCmdlineRegex []*regexp.Regexp
	minimumCPUPercent   float64
	minimumMemoryMB     float64
	logger              *slog.Logger
	previousCPU         map[cpuIdentity]cpuSample
	admitted            map[cpuIdentity]struct{}
	now                 func() time.Time
}

func NewScanner(logLevel string, includeNames, excludeNames []string, includePIDs []int32, includeCmdlineRegex []*regexp.Regexp, minimumCPUPercent, minimumMemoryMB float64) (*Scanner, error) {
	logger, err := newLogger(logLevel)
	if err != nil {
		return nil, errors.Join(ErrInvalidConfiguration, err)
	}

	if minimumCPUPercent < 0 {
		return nil, errors.Join(ErrInvalidConfiguration, errors.New("min-cpu-percent must be greater than or equal to zero"))
	}

	if minimumMemoryMB < 0 {
		return nil, errors.Join(ErrInvalidConfiguration, errors.New("min-memory-mb must be greater than or equal to zero"))
	}

	if _, err := process.Pids(); err != nil {
		return nil, errors.Join(ErrEnumerationFailed, err)
	}

	scanner := &Scanner{
		includeNames:        make(map[string]struct{}, len(includeNames)),
		excludeNames:        make(map[string]struct{}, len(excludeNames)),
		includePIDs:         make(map[int32]struct{}, len(includePIDs)),
		includeCmdlineRegex: append([]*regexp.Regexp(nil), includeCmdlineRegex...),
		minimumCPUPercent:   minimumCPUPercent,
		minimumMemoryMB:     minimumMemoryMB,
		logger:              logger,
		previousCPU:         make(map[cpuIdentity]cpuSample),
		admitted:            make(map[cpuIdentity]struct{}),
		now:                 time.Now,
	}

	for i := range includeNames {
		scanner.includeNames[includeNames[i]] = struct{}{}
	}

	for i := range excludeNames {
		scanner.excludeNames[excludeNames[i]] = struct{}{}
	}

	for i := range includePIDs {
		scanner.includePIDs[includePIDs[i]] = struct{}{}
	}

	return scanner, nil
}

func (s *Scanner) Update() (Collection, error) {
	startedAt := s.now()
	pids, err := process.Pids()
	if err != nil {
		return Collection{Duration: s.now().Sub(startedAt)}, errors.Join(ErrEnumerationFailed, err)
	}

	collection := Collection{
		CPUPercent:     make([]ProcessMetric, 0, len(pids)),
		ResidentMemory: make([]ProcessMetric, 0, len(pids)),
		VirtualMemory:  make([]ProcessMetric, 0, len(pids)),
	}

	currentCPU := make(map[cpuIdentity]struct{})

	for i := range pids {
		if pids[i] <= 0 {
			s.logger.Debug("skipping invalid pid from process enumeration", slog.Int("pid", int(pids[i])))
			continue
		}

		collection.ProcessesObserved++

		proc, err := process.NewProcess(pids[i])
		if err != nil {
			s.logger.Debug("process open failed", slog.Int("pid", int(pids[i])), slog.Any("error", errors.Join(ErrProcessAccess, err)))
			continue
		}

		sample, identity, ok := s.sampleProcess(startedAt, pids[i], proc)
		if identity != nil {
			currentCPU[*identity] = struct{}{}
		}

		if !ok {
			continue
		}

		if identity != nil {
			if _, alreadyAdmitted := s.admitted[*identity]; alreadyAdmitted {
				// Process was previously admitted; keep reporting regardless of current resource usage.
			} else if !s.matchResourceThresholds(sample) {
				continue
			} else {
				s.admitted[*identity] = struct{}{}
			}
		} else if !s.matchResourceThresholds(sample) {
			// No identity available (could not read create time); fall back to per-cycle threshold check.
			continue
		}

		collection = addProcessMetrics(collection, sample)
	}

	// If a process has not been seen for one collection cycle, consider it gone.
	for identity := range s.previousCPU {
		if _, ok := currentCPU[identity]; ok {
			continue
		}
		delete(s.previousCPU, identity)
	}

	for identity := range s.admitted {
		if _, ok := currentCPU[identity]; ok {
			continue
		}
		delete(s.admitted, identity)
	}

	collection.Duration = s.now().Sub(startedAt)
	return collection, nil
}

func (s *Scanner) sampleProcess(sampledAt time.Time, pid int32, proc *process.Process) (processSample, *cpuIdentity, bool) {
	processName := resolveProcessName(proc)

	// Process name lookups are cheaper than full command-line inspection, so apply them first.
	if !s.matchBasic(pid, processName) {
		return processSample{}, nil, false
	}

	if s.requiresCmdline() {
		cmdline, err := proc.Cmdline()
		if err != nil {
			s.logger.Debug("cmdline lookup failed", slog.Int("pid", int(pid)), slog.String("process_name", processName), slog.Any("error", errors.Join(ErrProcessAccess, err)))
			return processSample{}, nil, false
		}

		if !s.matchCmdline(cmdline) {
			return processSample{}, nil, false
		}
	}

	sample := processSample{
		PID:         pid,
		PIDLabel:    strconv.FormatInt(int64(pid), 10),
		ProcessName: processName,
	}

	// Memory
	if memoryInfo, err := proc.MemoryInfo(); err != nil {
		s.logger.Debug("memory lookup failed", slog.Int("pid", int(pid)), slog.String("process_name", processName), slog.Any("error", errors.Join(ErrProcessAccess, err)))
	} else {
		sample.ResidentMemory = float64(memoryInfo.RSS)
		sample.HasResidentMemory = true
		sample.VirtualMemory = float64(memoryInfo.VMS)
		sample.HasVirtualMemory = true
	}

	// Start Time (needed for CPU identity) and CPU Percent
	var identity *cpuIdentity
	if createTimeMillis, err := proc.CreateTime(); err != nil {
		s.logger.Debug("create-time lookup failed", slog.Int("pid", int(pid)), slog.String("process_name", processName), slog.Any("error", errors.Join(ErrProcessAccess, err)))
	} else {
		cpuKey := cpuIdentity{pid: pid, startTimeMillis: createTimeMillis}
		identity = &cpuKey

		if cpuPercent, ok := s.cpuPercentForProcess(sampledAt, cpuKey, proc, pid, processName); ok {
			sample.CPUPercent = cpuPercent
			sample.HasCPUPercent = true
		}
	}

	if !sample.HasResidentMemory && !sample.HasCPUPercent && !sample.HasVirtualMemory {
		return processSample{}, identity, false
	}

	return sample, identity, true
}

func (s *Scanner) cpuPercentForProcess(sampledAt time.Time, identity cpuIdentity, proc *process.Process, pid int32, processName string) (float64, bool) {
	times, err := proc.Times()
	if err != nil {
		s.logger.Debug("cpu times lookup failed", slog.Int("pid", int(pid)), slog.String("process_name", processName), slog.Any("error", errors.Join(ErrProcessAccess, err)))
		return 0, false
	}

	totalCPU := totalCPUTime(times)
	previous, ok := s.previousCPU[identity]
	s.previousCPU[identity] = cpuSample{totalCPU: totalCPU, time: sampledAt}
	if !ok {
		return 0, true
	}

	deltaCPU := totalCPU - previous.totalCPU
	deltaWall := sampledAt.Sub(previous.time).Seconds()
	if deltaCPU < 0 || deltaWall <= 0 {
		return 0, false
	}

	return 100 * deltaCPU / deltaWall, true
}

func (s *Scanner) matchBasic(pid int32, processName string) bool {
	if len(s.includePIDs) > 0 {
		if _, ok := s.includePIDs[pid]; !ok {
			return false
		}
	}

	if len(s.includeNames) > 0 {
		if _, ok := s.includeNames[processName]; !ok {
			return false
		}
	}

	if _, denied := s.excludeNames[processName]; denied {
		return false
	}

	return true
}

func (s *Scanner) requiresCmdline() bool {
	return len(s.includeCmdlineRegex) > 0
}

func (s *Scanner) matchCmdline(cmdline string) bool {
	for i := 0; i < len(s.includeCmdlineRegex); i++ {
		if s.includeCmdlineRegex[i].MatchString(cmdline) {
			return true
		}
	}

	return false
}

func (s *Scanner) matchResourceThresholds(sample processSample) bool {
	if s.minimumCPUPercent <= 0 && s.minimumMemoryMB <= 0 {
		return true
	}

	if s.minimumCPUPercent > 0 && sample.HasCPUPercent && sample.CPUPercent >= s.minimumCPUPercent {
		return true
	}

	if s.minimumMemoryMB > 0 && sample.HasResidentMemory {
		residentMemoryMB := sample.ResidentMemory / 1_000_000
		if residentMemoryMB >= s.minimumMemoryMB {
			return true
		}
	}

	return false
}

func resolveProcessName(proc *process.Process) string {
	if processName, err := proc.Name(); err == nil && processName != "" {
		return processName
	}

	if executablePath, err := proc.Exe(); err == nil && executablePath != "" {
		baseName := filepath.Base(executablePath)
		if baseName != "" && baseName != "." && baseName != "/" {
			return baseName
		}
	}

	return "unknown"
}

func totalCPUTime(times *cpu.TimesStat) float64 {
	return times.User + times.System
}

func addProcessMetrics(collection Collection, sample processSample) Collection {
	if sample.HasCPUPercent {
		collection.CPUPercent = append(collection.CPUPercent, ProcessMetric{PID: sample.PIDLabel, ProcessName: sample.ProcessName, Value: sample.CPUPercent})
	}

	if sample.HasResidentMemory {
		collection.ResidentMemory = append(collection.ResidentMemory, ProcessMetric{PID: sample.PIDLabel, ProcessName: sample.ProcessName, Value: sample.ResidentMemory})
	}

	if sample.HasVirtualMemory {
		collection.VirtualMemory = append(collection.VirtualMemory, ProcessMetric{PID: sample.PIDLabel, ProcessName: sample.ProcessName, Value: sample.VirtualMemory})
	}

	return collection
}

func newLogger(logLevel string) (*slog.Logger, error) {
	var level slog.Level
	if err := level.UnmarshalText([]byte(logLevel)); err != nil {
		return nil, err
	}

	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})), nil
}
