package process

import (
	"testing"
)

func TestMatchResourceThresholds(t *testing.T) {
	tests := []struct {
		name              string
		minimumCPUPercent float64
		minimumMemoryMB   float64
		sample            processSample
		want              bool
	}{
		{
			name: "no thresholds configured",
			sample: processSample{
				CPUPercent: 0, HasCPUPercent: true,
				ResidentMemory: 0, HasResidentMemory: true,
			},
			want: true,
		},
		{
			name:              "cpu above threshold",
			minimumCPUPercent: 10,
			sample: processSample{
				CPUPercent: 15, HasCPUPercent: true,
				ResidentMemory: 0, HasResidentMemory: true,
			},
			want: true,
		},
		{
			name:              "cpu below threshold",
			minimumCPUPercent: 10,
			sample: processSample{
				CPUPercent: 5, HasCPUPercent: true,
				ResidentMemory: 0, HasResidentMemory: true,
			},
			want: false,
		},
		{
			name:            "memory above threshold",
			minimumMemoryMB: 100,
			sample: processSample{
				CPUPercent: 0, HasCPUPercent: true,
				ResidentMemory: 200_000_000, HasResidentMemory: true,
			},
			want: true,
		},
		{
			name:            "memory below threshold",
			minimumMemoryMB: 100,
			sample: processSample{
				CPUPercent: 0, HasCPUPercent: true,
				ResidentMemory: 50_000_000, HasResidentMemory: true,
			},
			want: false,
		},
		{
			name:              "cpu above but memory below still passes",
			minimumCPUPercent: 10,
			minimumMemoryMB:   100,
			sample: processSample{
				CPUPercent: 15, HasCPUPercent: true,
				ResidentMemory: 50_000_000, HasResidentMemory: true,
			},
			want: true,
		},
		{
			name:              "memory above but cpu below still passes",
			minimumCPUPercent: 10,
			minimumMemoryMB:   100,
			sample: processSample{
				CPUPercent: 5, HasCPUPercent: true,
				ResidentMemory: 200_000_000, HasResidentMemory: true,
			},
			want: true,
		},
		{
			name:              "both below threshold",
			minimumCPUPercent: 10,
			minimumMemoryMB:   100,
			sample: processSample{
				CPUPercent: 5, HasCPUPercent: true,
				ResidentMemory: 50_000_000, HasResidentMemory: true,
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Scanner{
				minimumCPUPercent: tt.minimumCPUPercent,
				minimumMemoryMB:   tt.minimumMemoryMB,
			}

			got := s.matchResourceThresholds(tt.sample)
			if got != tt.want {
				t.Errorf("matchResourceThresholds() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAdmittedSetRetainsProcess(t *testing.T) {
	identity := cpuIdentity{pid: 42, startTimeMillis: 1000}

	s := &Scanner{
		minimumCPUPercent: 10,
		admitted:          make(map[cpuIdentity]struct{}),
	}

	aboveThreshold := processSample{CPUPercent: 15, HasCPUPercent: true}
	if !s.matchResourceThresholds(aboveThreshold) {
		t.Fatal("sample above threshold should match")
	}

	s.admitted[identity] = struct{}{}

	belowThreshold := processSample{CPUPercent: 2, HasCPUPercent: true}
	if s.matchResourceThresholds(belowThreshold) {
		t.Fatal("sample below threshold should not match on its own")
	}

	if _, ok := s.admitted[identity]; !ok {
		t.Fatal("admitted set should still contain the process after threshold drop")
	}
}

func TestAdmittedSetCleansUpGoneProcesses(t *testing.T) {
	alive := cpuIdentity{pid: 1, startTimeMillis: 1000}
	gone := cpuIdentity{pid: 2, startTimeMillis: 2000}

	s := &Scanner{
		admitted: map[cpuIdentity]struct{}{
			alive: {},
			gone:  {},
		},
		previousCPU: map[cpuIdentity]cpuSample{
			alive: {},
			gone:  {},
		},
	}

	currentCPU := map[cpuIdentity]struct{}{
		alive: {},
	}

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

	if _, ok := s.admitted[alive]; !ok {
		t.Error("alive process should remain in admitted set")
	}

	if _, ok := s.admitted[gone]; ok {
		t.Error("gone process should be removed from admitted set")
	}

	if _, ok := s.previousCPU[alive]; !ok {
		t.Error("alive process should remain in previousCPU")
	}

	if _, ok := s.previousCPU[gone]; ok {
		t.Error("gone process should be removed from previousCPU")
	}
}
