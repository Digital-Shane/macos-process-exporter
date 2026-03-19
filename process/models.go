package process

import (
	"errors"
	"time"
)

var (
	ErrEnumerationFailed    = errors.New("failed to enumerate processes")
	ErrProcessAccess        = errors.New("error accessing process")
	ErrInvalidConfiguration = errors.New("invalid scanner configuration")
)

// ProcessMetric is a single metric sample for one process.
type ProcessMetric struct {
	PID         string
	ProcessName string
	Value       float64
}

// Collection is the full result of one process scan.
type Collection struct {
	CPUPercent        []ProcessMetric
	ResidentMemory    []ProcessMetric
	VirtualMemory     []ProcessMetric
	Duration          time.Duration
	ProcessesObserved int
}

type processSample struct {
	PID               int32
	PIDLabel          string
	ProcessName       string
	CPUPercent        float64
	HasCPUPercent     bool
	ResidentMemory    float64
	HasResidentMemory bool
	VirtualMemory     float64
	HasVirtualMemory  bool
}

type cpuIdentity struct {
	pid             int32
	startTimeMillis int64
}

type cpuSample struct {
	totalCPU float64
	time     time.Time
}
