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

package reset

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/container-engine-accelerators/pkg/gpu/nvidia/gpusharing"
	"github.com/golang/glog"
	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (r *Runner) Register(reg prometheus.Registerer) error {
	return errors.Join(reg.Register(r.outcomes), reg.Register(r.durations))
}
func (r *Runner) recordOutcome(c Code) { r.outcomes.WithLabelValues(string(c)).Inc() }
func (r *Runner) refreshMonitors() {
	if dr, ok := r.monitors.(interface{ RefreshDevices() }); ok {
		dr.RefreshDevices()
	}
}
func ParseTarget(raw string, physical []PhysicalGPU) (Target, error) {
	physSet := make(map[PhysicalGPU]bool, len(physical))
	var uniquePhys, gpus []PhysicalGPU
	for _, g := range physical {
		if _, err := parseMinor(g); err == nil && !physSet[g] {
			physSet[g], uniquePhys = true, append(uniquePhys, g)
		}
	}
	if raw == "all" && len(uniquePhys) > 0 {
		return Target{Raw: raw, All: true, GPUs: sortPhysicalGPUs(uniquePhys)}, nil
	}
	seen := make(map[PhysicalGPU]bool)
	for _, seg := range strings.Split(raw, "-") {
		gpu := PhysicalGPU("nvidia" + seg)
		if raw == "" || seen[gpu] || !physSet[gpu] {
			return Target{}, &Abort{Code: CodeInvalidTarget, Message: fmt.Sprintf("invalid target %q", raw)}
		}
		seen[gpu], gpus = true, append(gpus, gpu)
	}
	return Target{Raw: raw, GPUs: sortPhysicalGPUs(gpus)}, nil
}
func (r *Runner) checkPlatform(t Target) error {
	if r.cfg.FractionDivisor > 1 {
		return &Abort{Code: CodeUnsupportedNode, Message: "GPU reset is not supported on vGPU (fractional GPU) machine types"}
	}
	if sw, _ := filepath.Glob(filepath.Join(r.devDir, "nvidia-nvswitch*")); len(sw) > 0 {
		if ap, ok := r.nvml.(interface {
			IsAmpere(PhysicalGPU) (bool, error)
		}); ok {
			for _, gpu := range t.GPUs {
				if amp, err := ap.IsAmpere(gpu); err != nil {
					return &Abort{Code: CodeNVMLFailed, Message: fmt.Sprintf("failed to query NVML architecture for %s: %v", gpu, err)}
				} else if amp {
					return &Abort{Code: CodeUnsupportedNode, Message: "GPU reset is not supported on A2 machine types"}
				}
			}
		}
	}
	if r.cfg.Sharing == gpusharing.MPS {
		return &Abort{Code: CodeUnsupportedMode, Message: "GPU reset is not supported on MPS nodes"}
	}
	return nil
}
func (r *Runner) physicalGPUs() []PhysicalGPU {
	if r.devices == nil {
		return nil
	}
	ids := r.devices.PhysicalGPUIDs()
	out := make([]PhysicalGPU, len(ids))
	for i, id := range ids {
		out[i] = PhysicalGPU(id)
	}
	return out
}
func (r *Runner) setGPUHealth(gpu PhysicalGPU, h Health) {
	if r.devices == nil {
		return
	}
	for _, id := range r.deviceIDs(gpu) {
		if h == Healthy {
			r.devices.SetHealthy(id, ReasonGPUReset)
			r.devices.SetHealthy(id, ReasonXID)
		} else {
			r.devices.SetUnhealthy(id, ReasonGPUReset)
		}
	}
}
func (r *Runner) pushUndo(fn func()) { r.undo = append(r.undo, fn) }
func (r *Runner) unwindUndo() {
	for i := len(r.undo) - 1; i >= 0; i-- {
		r.undo[i]()
	}
	r.undo = nil
}
func (r *Runner) enterPhase(next Phase) {
	now := r.now()
	if p := r.status.LastRequest.Phase; p != "" {
		elapsed := max(now.Sub(r.phaseStart), 0)
		r.durations.WithLabelValues(string(p)).Observe(elapsed.Seconds())
		glog.V(2).Infof("gpu reset phase: target=%q from=%s to=%s elapsed=%s", r.status.LastRequest.Target, p, cmp.Or(string(next), "end"), elapsed)
	}
	r.status.LastRequest.Phase, r.phaseStart = cmp.Or(next, r.status.LastRequest.Phase), now
}
func (r *Runner) finishRun() Status {
	r.enterPhase("")
	r.status.LastRequest.Duration = metav1.Duration{Duration: r.phaseStart.Sub(r.status.LastRequest.Timestamp.Time)}
	r.recordOutcome(r.status.LastRequest.OverallStatus)
	return r.status
}
func (r *Runner) fail(err error, defaultCode Code, contextMsg string) Status {
	var ab *Abort
	if !errors.As(err, &ab) || ab == nil {
		if contextMsg != "" {
			err = fmt.Errorf("%s: %w", contextMsg, err)
		}
		ab = &Abort{Code: defaultCode, Message: err.Error()}
	}
	ab.Code = cmp.Or(ab.Code, defaultCode, CodeReconcileFailed)
	r.unwindUndo()
	now := metav1.NewTime(r.now())
	r.status.LastRequest.OverallStatus, r.status.LastRequest.Message = ab.Code, ab.Message
	for gpu := range r.status.Devices {
		r.setDevice(gpu, func(ds *DeviceStatus) {
			ds.Status, ds.Message, ds.LastUpdated, ds.AllocatedPods = ab.Code, ab.Message, now, r.allocatedPods[gpu]
			if procs := ab.Blocking[gpu]; len(procs) > 0 {
				ds.BlockingPIDs = procs
			}
		})
	}
	return r.finishRun()
}
func (r *Runner) Run(ctx context.Context, raw string) Status {
	return r.runWithKind(ctx, KindGraceful, raw)
}
func (r *Runner) runWithKind(ctx context.Context, kind TriggerKind, raw string) Status {
	kind, startTime := cmp.Or(kind, KindGraceful), r.now()
	r.undo, r.allocatedPods, r.priorPersistence, r.phaseStart, r.idleDeadline = nil, nil, nil, startTime, time.Time{}
	r.status = Status{LastRequest: Request{Target: raw, Kind: kind, Phase: PhaseValidate, OverallStatus: CodeInProgress, Timestamp: metav1.NewTime(startTime)}}
	defer r.unwindUndo()
	target, err := ParseTarget(raw, r.physicalGPUs())
	if err != nil {
		return r.fail(err, CodeInvalidTarget, "validate target")
	}
	if err := r.checkPlatform(target); err != nil {
		return r.fail(err, CodeUnsupportedNode, "check platform")
	}
	if kind == KindForced { // Remove to enable forced reset.
		return r.fail(&Abort{Code: CodeUnsupportedMode, Message: "forced GPU reset is not supported yet"}, "", "")
	}
	for _, gpu := range target.GPUs {
		r.setDevice(gpu, func(ds *DeviceStatus) { ds.Status, ds.LastUpdated = CodeInProgress, metav1.NewTime(r.now()) })
	}
	r.enterPhase(PhaseMarkUnhealthy)
	for _, gpu := range target.GPUs {
		if r.devices == nil {
			break
		}
		ids := r.deviceIDs(gpu)
		r.pushUndo(func() {
			for _, id := range ids {
				r.devices.SetHealthy(id, ReasonGPUReset)
			}
		})
		for _, id := range ids {
			r.devices.SetUnhealthy(id, ReasonGPUReset)
		}
	}
	r.enterPhase(PhaseResolve)
	pci := make(map[PhysicalGPU]string, len(target.GPUs))
	for _, gpu := range target.GPUs {
		busID, err := resolvePCIBusID(r.nvml, gpu)
		if err != nil {
			return r.fail(err, CodeNVMLFailed, "")
		}
		pci[gpu] = busID
		r.setDevice(gpu, func(ds *DeviceStatus) { ds.PCIBusID, ds.LastUpdated = busID, metav1.NewTime(r.now()) })
	}
	r.enterPhase(PhaseAttribute)
	candidates, err := r.attribute(ctx, target.GPUs)
	if err != nil {
		return r.fail(err, CodeNVMLFailed, "attribute processes")
	}
	// TODO(ankitjoju-google): When kind == KindForced, publish r.allocatedPods to the target-pods node annotation here so accelerator-operator evicts blocking pods before PhaseWaitForIdle.
	r.enterPhase(PhaseWaitForIdle)
	r.idleDeadline = r.now().Add(idleTimeout)
	if err := r.waitForIdle(ctx, target.GPUs, candidates); err != nil {
		return r.fail(err, CodeGPUBusy, "wait for target GPUs to become idle")
	}
	r.enterPhase(PhaseReleasePersistence)
	undoCtx := context.WithoutCancel(ctx)
	r.priorPersistence = make(map[PhysicalGPU]bool, len(target.GPUs))
	for _, gpu := range target.GPUs {
		on, err := r.nvml.Persistence(gpu)
		if err != nil {
			return r.fail(err, CodeNVMLFailed, "query persistence on "+string(gpu))
		}
		r.priorPersistence[gpu] = on
		if !on {
			continue
		}
		if err := r.nvml.SetPersistence(gpu, false); err != nil {
			return r.fail(err, CodeHardwareFailure, "disable persistence on "+string(gpu))
		}
		r.pushUndo(func() { _ = r.nvml.SetPersistence(gpu, true) })
	}
	// Gate /proc/*/fd before PreReset/ReleaseGPUs (avoiding MIG teardown on busy GPUs);
	// a final single-shot check also runs immediately before PhaseReset because any raw
	// open /dev/nvidiaX fd causes nvidia.ko (nv_pci_remove) to sleep uninterruptibly in unbind.
	r.enterPhase(PhaseGate)
	if err := r.gate(ctx, target.GPUs); err != nil {
		return r.fail(err, CodeGPUBusy, "global /proc fd gate")
	}
	var monitorsStopped bool
	restartMonitorsOnce := func() {
		if monitorsStopped && r.monitors != nil {
			monitorsStopped = false
			_ = r.monitors.Start()
		}
	}
	r.enterPhase(PhasePreReset)
	if r.mode != nil {
		r.pushUndo(func() {
			defer restartMonitorsOnce()
			if r.mode.Converge(undoCtx, target.GPUs) == nil {
				r.refreshMonitors()
			}
		})
		if err := r.mode.PreReset(ctx, target.GPUs); err != nil {
			return r.fail(err, CodeGPUBusy, "pre-reset mode prepare")
		}
	}
	r.enterPhase(PhaseReleaseGPUs)
	if r.monitors != nil {
		r.monitors.Stop()
		monitorsStopped = true
		if r.mode == nil {
			r.pushUndo(restartMonitorsOnce)
		}
	}
	if err := r.nvml.Shutdown(); err != nil {
		return r.fail(err, CodeNVMLFailed, "shutdown NVML")
	}
	r.pushUndo(func() { _ = r.nvml.Init() })
	r.idleDeadline = r.now()
	if err := r.gate(ctx, target.GPUs); err != nil {
		return r.fail(err, CodeGPUBusy, "pre-reset /proc fd gate")
	}
	r.enterPhase(PhaseReset)
	results := r.resetGPUs(ctx, pci)
	var resetSucceeded []PhysicalGPU
	var firstInUseErr error
	anyInUse := false
	for _, gpu := range target.GPUs {
		res := results[gpu]
		r.setDevice(gpu, func(ds *DeviceStatus) {
			ds.Attempts, ds.LastUpdated, ds.AllocatedPods = res.Attempts, metav1.NewTime(r.now()), r.allocatedPods[gpu]
		})
		if res.InUse {
			anyInUse, firstInUseErr = true, cmp.Or(firstInUseErr, res.Err)
		} else if res.Err == nil {
			resetSucceeded = append(resetSucceeded, gpu)
		}
	}
	if len(resetSucceeded) == 0 && anyInUse {
		r.idleDeadline = r.now()
		var gateAb *Abort
		_ = errors.As(r.gate(undoCtx, target.GPUs), &gateAb)
		ab := &Abort{Code: CodeGPUBusy, Message: fmt.Sprintf("driver reported GPU in use: %v", firstInUseErr)}
		if gateAb != nil {
			ab.Blocking = gateAb.Blocking
		}
		return r.fail(ab, CodeGPUBusy, "")
	}
	r.undo = []func(){restartMonitorsOnce}
	r.enterPhase(PhaseRecover)
	nvmlInitErr := r.nvml.Init()
	var rec recoverOutcome
	if nvmlInitErr == nil {
		rec = r.recover(ctx, resetSucceeded, false)
	}
	r.enterPhase(PhaseConverge)
	var conv convergeOutcome
	if nvmlInitErr == nil {
		var pmGPUs []PhysicalGPU
		for _, gpu := range target.GPUs {
			if r.priorPersistence[gpu] {
				pmGPUs = append(pmGPUs, gpu)
			}
		}
		conv = r.converge(ctx, rec, pmGPUs)
	}
	var monitorsErr error
	r.undo = nil
	if r.monitors != nil {
		monitorsStopped = false
		monitorsErr = r.monitors.Start()
	}
	nowConv, succeeded, firstErr, counts := metav1.NewTime(r.now()), 0, "", make(map[Code]int)
	for _, gpu := range target.GPUs {
		res := results[gpu]
		code, msg, h := CodeSucceeded, "Reset succeeded and NVML verified healthy", Healthy
		switch {
		case res.InUse && res.Err != nil:
			code, msg = CodeGPUBusy, res.Err.Error()
		case res.InUse:
			code, msg = CodeGPUBusy, "driver reported GPU in use by another process"
		case res.Err != nil:
			code, msg = CodeHardwareFailure, res.Err.Error()
		case nvmlInitErr != nil:
			code, msg = CodeNVMLFailed, "NVML re-initialization failed: "+nvmlInitErr.Error()
		case rec.fabricErr != nil:
			code, msg = CodeReconcileFailed, "NVLink fabric training failed: "+rec.fabricErr.Error()
		case conv.pmErrs[gpu] != nil:
			code, msg = CodeReconcileFailed, "failed to re-enable persistence mode: "+conv.pmErrs[gpu].Error()
		case conv.convErr != nil:
			code, msg = CodeReconcileFailed, "mode converge failed: "+conv.convErr.Error()
		case monitorsErr != nil:
			code, msg = CodeReconcileFailed, "failed to restart monitors: "+monitorsErr.Error()
		}
		if code != CodeSucceeded {
			h, firstErr = Unhealthy, cmp.Or(firstErr, msg)
		} else {
			succeeded++
		}
		r.setGPUHealth(gpu, h)
		r.setDevice(gpu, func(ds *DeviceStatus) { ds.Status, ds.Message, ds.LastUpdated = code, msg, nowConv })
		counts[code]++
	}
	r.enterPhase(PhaseDone)
	req := &r.status.LastRequest
	switch {
	case succeeded == len(target.GPUs):
		req.OverallStatus, req.Message = CodeSucceeded, fmt.Sprintf("reset succeeded for %d GPU(s)", succeeded)
	case succeeded > 0:
		req.OverallStatus, req.Message = CodePartialFailure, fmt.Sprintf("%d of %d GPU(s) reset succeeded; %d failed (%s)", succeeded, len(target.GPUs), len(target.GPUs)-succeeded, firstErr)
	case counts[CodeReconcileFailed] > 0:
		req.OverallStatus, req.Message = CodeReconcileFailed, firstErr
	case counts[CodeNVMLFailed] > 0:
		req.OverallStatus, req.Message = CodeNVMLFailed, firstErr
	default:
		req.OverallStatus, req.Message = CodeHardwareFailure, firstErr
	}
	return r.finishRun()
}

type recoverOutcome struct {
	pci       map[PhysicalGPU]string
	nvmlOK    []PhysicalGPU
	nvmlErrs  map[PhysicalGPU]error
	fabricErr error
}

type convergeOutcome struct {
	pmErrs  map[PhysicalGPU]error
	convErr error
}

func (r *Runner) recover(ctx context.Context, gpus []PhysicalGPU, verifyNVML bool) recoverOutcome {
	out := recoverOutcome{
		pci:      make(map[PhysicalGPU]string, len(gpus)),
		nvmlOK:   gpus,
		nvmlErrs: make(map[PhysicalGPU]error, len(gpus)),
	}
	if verifyNVML {
		out.nvmlOK = nil
		for _, gpu := range gpus {
			busID, err := resolvePCIBusID(r.nvml, gpu)
			if err != nil {
				out.nvmlErrs[gpu] = err
				continue
			}
			out.pci[gpu] = busID
			out.nvmlOK = append(out.nvmlOK, gpu)
		}
	}
	if len(out.nvmlOK) > 0 {
		out.fabricErr = r.waitFabric(ctx, out.nvmlOK)
	}
	return out
}

func (r *Runner) converge(ctx context.Context, rec recoverOutcome, pmGPUs []PhysicalGPU) convergeOutcome {
	out := convergeOutcome{pmErrs: make(map[PhysicalGPU]error, len(pmGPUs))}
	if r.nvml != nil {
		for _, gpu := range pmGPUs {
			if rec.nvmlErrs[gpu] == nil {
				out.pmErrs[gpu] = r.nvml.SetPersistence(gpu, true)
			}
		}
	}
	toConverge := slices.DeleteFunc(slices.Clone(rec.nvmlOK), func(g PhysicalGPU) bool {
		return rec.fabricErr != nil || out.pmErrs[g] != nil
	})
	if len(toConverge) > 0 && r.mode != nil {
		out.convErr = r.mode.Converge(ctx, toConverge)
	}
	if len(toConverge) > 0 && out.convErr == nil {
		r.refreshMonitors()
	}
	return out
}

// RecoverInterrupted reconciles target GPUs left in progress across a plugin restart
// using the same NVML/fabric readiness and mode converge checks as a normal run.
func (r *Runner) RecoverInterrupted(ctx context.Context, target string, kind TriggerKind, prev Status) Status {
	cleanCtx := context.WithoutCancel(ctx)
	baseMsg := "plugin restarted while GPU reset was in progress; run was not resumed"
	gpus := r.interruptedGPUs(target, prev)
	if len(gpus) == 0 {
		return r.interruptedStatus(target, kind, baseMsg, nil)
	}
	rec := r.recover(cleanCtx, gpus, true)
	conv := r.converge(cleanCtx, rec, gpus)
	nowMeta := metav1.NewTime(r.now())
	devices := make(map[PhysicalGPU]DeviceStatus, len(gpus))
	var firstErr string
	for _, gpu := range gpus {
		var errMsg string
		switch {
		case rec.nvmlErrs[gpu] != nil:
			errMsg = fmt.Sprintf("NVML check failed: %v", rec.nvmlErrs[gpu])
		case rec.fabricErr != nil:
			errMsg = fmt.Sprintf("NVLink fabric training failed: %v", rec.fabricErr)
		case conv.pmErrs[gpu] != nil:
			errMsg = fmt.Sprintf("restore persistence failed: %v", conv.pmErrs[gpu])
		case conv.convErr != nil:
			errMsg = fmt.Sprintf("recovery converge failed: %v", conv.convErr)
		}
		h, devMsg := Healthy, baseMsg
		if errMsg != "" {
			h, devMsg = Unhealthy, fmt.Sprintf("%s (%s)", baseMsg, errMsg)
			firstErr = cmp.Or(firstErr, errMsg)
		}
		r.setGPUHealth(gpu, h)
		ds := prev.Devices[gpu]
		ds.PCIBusID = cmp.Or(ds.PCIBusID, rec.pci[gpu])
		ds.Status, ds.Message, ds.LastUpdated = CodeInterrupted, devMsg, nowMeta
		devices[gpu] = ds
	}
	msg := baseMsg
	if firstErr != "" {
		msg = fmt.Sprintf("%s (%s)", baseMsg, firstErr)
	}
	return r.interruptedStatus(target, kind, msg, devices)
}

func (r *Runner) interruptedGPUs(target string, prev Status) []PhysicalGPU {
	if len(prev.Devices) > 0 {
		return sortPhysicalGPUs(slices.Collect(maps.Keys(prev.Devices)))
	}
	if target != "" {
		if parsed, err := ParseTarget(target, r.physicalGPUs()); err == nil {
			return sortPhysicalGPUs(parsed.GPUs)
		}
		return nil
	}
	if prev.LastRequest.OverallStatus == CodeInProgress {
		return sortPhysicalGPUs(r.physicalGPUs())
	}
	return nil
}

func (r *Runner) interruptedStatus(target string, kind TriggerKind, msg string, devices map[PhysicalGPU]DeviceStatus) Status {
	r.recordOutcome(CodeInterrupted)
	return Status{
		LastRequest: Request{
			Target:        target,
			Kind:          cmp.Or(kind, KindGraceful),
			Phase:         PhaseDone,
			OverallStatus: CodeInterrupted,
			Message:       msg,
			Timestamp:     metav1.NewTime(r.now()),
		},
		Devices: devices,
	}
}
