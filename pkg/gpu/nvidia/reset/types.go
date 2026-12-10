// Copyright 2026 Google Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package reset implements in-process NVIDIA GPU reset for the GKE device plugin.
package reset

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/container-engine-accelerators/pkg/gpu/nvidia/gpusharing"
	"github.com/GoogleCloudPlatform/container-engine-accelerators/pkg/gpu/nvidia/metrics"
	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

const (
	TriggerLabel, ForcedResetLabel, StatusLabel                                  = "cloud.google.com/perform-gpu-reset", "cloud.google.com/perform-forced-gpu-reset", "cloud.google.com/gpu-reset-status"
	StatusDetailsAnnotation, nvidiaSMI                                           = "cloud.google.com/gpu-reset-status-details", "/usr/local/nvidia/bin/nvidia-smi"
	KindGraceful, KindForced, Healthy, Unhealthy                                 = TriggerKind("graceful"), TriggerKind("forced"), Health(pluginapi.Healthy), Health(pluginapi.Unhealthy)
	CodeInProgress, CodeSucceeded, CodePartialFailure                            = Code("InProgress"), Code("Succeeded"), Code("PartialFailure")
	CodeInvalidTarget, CodeUnsupportedNode, CodeUnsupportedMode, CodeRequiresAll = Code("Error-Invalid-Target"), Code("Error-Unsupported-Node"), Code("Error-Unsupported-Mode"), Code("Error-Requires-All")
	CodeNVMLFailed, CodeGPUBusy, CodeHardwareFailure, CodeReconcileFailed        = Code("Error-NVML-Failed"), Code("Error-GPU-Busy"), Code("Error-Hardware-Failure"), Code("Error-Reconcile-Failed")
	CodeInterrupted, PhaseValidate, PhaseMarkUnhealthy, PhaseResolve             = Code("Error-Interrupted"), Phase("Validate"), Phase("MarkUnhealthy"), Phase("Resolve")
	PhaseAttribute, PhaseWaitForIdle, PhaseReleasePersistence, PhaseGate         = Phase("Attribute"), Phase("WaitForIdle"), Phase("ReleasePersistence"), Phase("Gate")
	PhasePreReset, PhaseReleaseGPUs, PhaseReset, PhaseRecover, PhaseConverge     = Phase("PreReset"), Phase("ReleaseGPUs"), Phase("Reset"), Phase("Recover"), Phase("Converge")
	PhaseDone, ReasonGPUReset, ReasonXID                                         = Phase("Done"), "gpu-reset", "xid"
)

type (
	TriggerKind string
	PhysicalGPU string
	Code        string
	Phase       string
	Health      string
	Target      struct {
		Raw  string
		All  bool
		GPUs []PhysicalGPU
	}
	Status struct {
		LastRequest Request                      `json:"lastRequest"`
		Devices     map[PhysicalGPU]DeviceStatus `json:"devices,omitempty"`
	}
	Request struct {
		Target          string          `json:"target"`
		Kind            TriggerKind     `json:"kind"`
		Phase           Phase           `json:"phase"`
		OverallStatus   Code            `json:"overallStatus"`
		Message         string          `json:"message,omitempty"`
		Duration        metav1.Duration `json:"duration"`
		Timestamp       metav1.Time     `json:"timestamp"`
		RejectedRequest string          `json:"rejectedRequest,omitempty"`
	}
	DeviceStatus struct {
		PCIBusID      string            `json:"pciBusId,omitempty"`
		Status        Code              `json:"status"`
		Message       string            `json:"message,omitempty"`
		AllocatedPods []string          `json:"allocatedPods,omitempty"`
		BlockingPIDs  []BlockingProcess `json:"blockingPIDs,omitempty"`
		Attempts      int               `json:"attempts,omitempty"`
		LastUpdated   metav1.Time       `json:"lastUpdated"`
	}
	BlockingProcess struct {
		PID    int    `json:"pid"`
		Comm   string `json:"comm"`
		Pod    string `json:"pod,omitempty"`
		Cgroup string `json:"cgroup,omitempty"`
	}
	Abort struct {
		Code     Code
		Message  string
		Blocking map[PhysicalGPU][]BlockingProcess
	}
	Config struct {
		PartitionSize                           string
		Sharing                                 gpusharing.GPUSharingStrategy
		MaxSharedClientsPerGPU, FractionDivisor int
	}
	Mode interface {
		DeviceIDs(gpu PhysicalGPU) []string
		PreReset(ctx context.Context, gpus []PhysicalGPU) error
		Converge(ctx context.Context, gpus []PhysicalGPU) error
	}
	// Devices manages device health using taint-like unhealthy reasons.
	// SetUnhealthy adds reason and marks the device Unhealthy; SetHealthy removes
	// reason and marks the device Healthy only when no reasons remain.
	Devices interface {
		PhysicalGPUIDs() []string
		SetUnhealthy(id, reason string)
		SetHealthy(id, reason string)
	}
	Monitors interface {
		Stop()
		Start() error
	}
	NVML interface {
		Init() error
		Shutdown() error
		PCIBusID(gpu PhysicalGPU) (string, error)
		Processes(gpu PhysicalGPU) ([]int, error)
		FabricReady(gpu PhysicalGPU) (bool, error)
		Persistence(gpu PhysicalGPU) (bool, error)
		SetPersistence(gpu PhysicalGPU, enabled bool) error
	}
	NodeWriter interface {
		WriteStatus(ctx context.Context, s Status) error
		Finalize(ctx context.Context, s Status) error
		Event(eventType, reason, message string)
	}
	executor interface {
		Run(ctx context.Context, bin string, args ...string) ([]byte, error)
	}
	Runner struct {
		cfg                                  Config
		mode                                 Mode
		devices                              Devices
		monitors                             Monitors
		nvml                                 NVML
		run                                  executor
		devDir, procRoot, podResourcesSocket string
		selfPID                              int
		now                                  func() time.Time
		sleep                                func(context.Context, time.Duration) error
		jitter                               func(time.Duration) time.Duration
		undo                                 []func()
		allocatedPods                        map[PhysicalGPU][]string
		priorPersistence                     map[PhysicalGPU]bool
		phaseStart, idleDeadline             time.Time
		status                               Status
		outcomes                             *prometheus.CounterVec
		durations                            *prometheus.HistogramVec
	}
)

func (a *Abort) Error() string { return fmt.Sprintf("%s: %s", a.Code, a.Message) }
func NewRunner(cfg Config, mode Mode, devices Devices, monitors Monitors, nvml NVML) *Runner {
	return &Runner{
		cfg: cfg, mode: mode, devices: devices, monitors: monitors, nvml: cmp.Or[NVML](nvml, NewNVML()), run: execExecutor{},
		devDir: "/dev", procRoot: defaultProcRoot, selfPID: os.Getpid(), podResourcesSocket: metrics.DefaultPodResourcesSocket,
		now: time.Now, sleep: realSleep, jitter: realJitter,
		outcomes:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gpu_reset_outcomes_total", Help: "GPU reset outcomes by code."}, []string{"code"}),
		durations: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "gpu_reset_phase_duration_seconds", Help: "GPU reset phase durations.", Buckets: prometheus.DefBuckets}, []string{"phase"}),
	}
}
func (r *Runner) setDevice(gpu PhysicalGPU, fn func(*DeviceStatus)) {
	if r.status.Devices == nil {
		r.status.Devices = make(map[PhysicalGPU]DeviceStatus)
	}
	ds := r.status.Devices[gpu]
	fn(&ds)
	r.status.Devices[gpu] = ds
}
func (r *Runner) deviceIDs(gpu PhysicalGPU) []string {
	if r.mode != nil {
		if ids := r.mode.DeviceIDs(gpu); len(ids) > 0 {
			return ids
		}
	}
	return []string{string(gpu)}
}
func parseMinor(gpu PhysicalGPU) (int, error) {
	s, ok := strings.CutPrefix(string(gpu), "nvidia")
	if !ok || s == "" || (len(s) > 1 && s[0] == '0') || strings.TrimLeft(s, "0123456789") != "" {
		return -1, fmt.Errorf("invalid physical GPU name %q", gpu)
	}
	return strconv.Atoi(s)
}
func sortPhysicalGPUs(gpus []PhysicalGPU) []PhysicalGPU {
	slices.SortFunc(gpus, func(a, b PhysicalGPU) int {
		ma, _ := parseMinor(a)
		mb, _ := parseMinor(b)
		return cmp.Or(cmp.Compare(ma, mb), cmp.Compare(a, b))
	})
	return gpus
}
func resolvePCIBusID(nvml NVML, gpu PhysicalGPU) (string, error) {
	if _, err := parseMinor(gpu); err != nil || nvml == nil {
		return "", cmp.Or(err, fmt.Errorf("resolve PCI bus ID for %s: nil NVML", gpu))
	}
	busID, err := nvml.PCIBusID(gpu)
	if busID = strings.TrimSpace(busID); err != nil || busID == "" {
		return "", fmt.Errorf("resolve PCI bus ID for %s: %w", gpu, cmp.Or(err, errors.New("empty PCI bus ID")))
	}
	return busID, nil
}
