// Copyright 2023 The gVisor Authors.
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

package nvproxy

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/nvgpu"
	"gvisor.dev/gvisor/pkg/seccomp"
	"gvisor.dev/gvisor/pkg/sentry/devices/nvproxy/nvconf"
)

func TestInit(t *testing.T) {
	// Test that initializing all driverABI works (does not panic or anything).
	Init()
	for _, abi := range abis {
		abi.cons()
	}
}

func TestCUDADeviceMap(t *testing.T) {
	old0 := &DeviceRemapID{UUID: "GPU-old-b"}
	old1 := &DeviceRemapID{UUID: "GPU-old-a"}
	got, err := CUDADeviceMap(&DeviceRemapping{NewDeviceByOld: map[*DeviceRemapID]*DeviceRemapID{
		old0: {UUID: "GPU-new-b"},
		old1: {UUID: "GPU-new-a"},
	}})
	if err != nil {
		t.Fatalf("CUDADeviceMap() failed: %v", err)
	}
	if want := "GPU-old-a=GPU-new-a,GPU-old-b=GPU-new-b"; got != want {
		t.Fatalf("CUDADeviceMap() = %q, want %q", got, want)
	}
}

func TestMakeDeviceRemappingPairsInPCIOrder(t *testing.T) {
	const n = 8
	// After a reboot, the same GPUs can come back with minor numbers and
	// device instances in a different order.
	var oldIDs, newIDs []DeviceRemapID
	for i := uint32(0); i < n; i++ {
		oldIDs = append(oldIDs, DeviceRemapID{Minor: i, DeviceInstance: n - 1 - i, GPUID: (i + 1) << 8, UUID: fmt.Sprintf("GPU-%d", i)})
		gpu := (i + n/2) % n
		newIDs = append(newIDs, DeviceRemapID{Minor: i, DeviceInstance: (i + 3) % n, GPUID: (gpu + 1) << 8, UUID: fmt.Sprintf("GPU-%d", gpu)})
	}
	dr, err := MakeDeviceRemapping(oldIDs, newIDs)
	if err != nil {
		t.Fatalf("MakeDeviceRemapping() failed: %v", err)
	}
	if len(dr.NewDeviceByOld) != n {
		t.Fatalf("MakeDeviceRemapping() paired %d devices, want %d", len(dr.NewDeviceByOld), n)
	}
	for oldID, newID := range dr.NewDeviceByOld {
		if newID.UUID != oldID.UUID {
			t.Errorf("device %v paired with %v, want the same GPU", oldID, newID)
		}
		if dr.OldDeviceByMinor[oldID.Minor] != oldID || dr.OldDeviceByDeviceInstance[oldID.DeviceInstance] != oldID {
			t.Errorf("device %v is not indexed by its minor and device instance", oldID)
		}
	}
}

func TestRestoredDeviceInstanceView(t *testing.T) {
	remap := func(oldInstances, newInstances []uint32) *DeviceRemapping {
		var oldIDs, newIDs []DeviceRemapID
		for i := range oldInstances {
			oldIDs = append(oldIDs, DeviceRemapID{GPUID: uint32(i), DeviceInstance: oldInstances[i]})
			newIDs = append(newIDs, DeviceRemapID{GPUID: uint32(i), DeviceInstance: newInstances[i]})
		}
		dr, err := MakeDeviceRemapping(oldIDs, newIDs)
		if err != nil {
			t.Fatalf("MakeDeviceRemapping() failed: %v", err)
		}
		return dr
	}
	for _, test := range []struct {
		name  string
		dr    *DeviceRemapping
		saved map[uint32]uint32
		want  map[uint32]uint32
	}{
		{
			name: "same GPUs",
			dr:   remap([]uint32{0, 1}, []uint32{0, 1}),
			want: map[uint32]uint32{},
		},
		{
			name: "moved",
			dr:   remap([]uint32{0, 1}, []uint32{5, 3}),
			want: map[uint32]uint32{5: 0, 3: 1},
		},
		{
			name:  "moved again",
			dr:    remap([]uint32{3, 5}, []uint32{6, 7}),
			saved: map[uint32]uint32{3: 0, 5: 1},
			want:  map[uint32]uint32{6: 0, 7: 1},
		},
		{
			name:  "moved back",
			dr:    remap([]uint32{3, 5}, []uint32{0, 1}),
			saved: map[uint32]uint32{3: 0, 5: 1},
			want:  map[uint32]uint32{},
		},
		{
			name: "started after the last restore",
			dr:   remap([]uint32{3, 5}, []uint32{6, 7}),
			want: map[uint32]uint32{6: 3, 7: 5},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := restoredDeviceInstanceView(test.dr, test.saved); !maps.Equal(got, test.want) {
				t.Errorf("restoredDeviceInstanceView() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestCUDADeviceMapRejectsMissingUUID(t *testing.T) {
	_, err := CUDADeviceMap(&DeviceRemapping{NewDeviceByOld: map[*DeviceRemapID]*DeviceRemapID{
		{UUID: "GPU-old"}: {},
	}})
	if err == nil {
		t.Fatal("CUDADeviceMap() succeeded with a missing restored UUID")
	}
}

func TestResolveDriverABI(t *testing.T) {
	tests := []struct {
		name             string
		driverVersion    nvconf.DriverVersion
		allowUnsupported bool
		want             nvconf.DriverVersion
		wantExact        bool
		wantErr          bool
	}{
		{
			name:          "supported exact match",
			driverVersion: nvconf.NewDriverVersion(590, 48, 1),
			want:          nvconf.NewDriverVersion(590, 48, 1),
			wantExact:     true,
		},
		{
			name:             "unsupported exact match allowed",
			driverVersion:    nvconf.NewDriverVersion(595, 71, 5),
			allowUnsupported: true,
			want:             nvconf.NewDriverVersion(595, 71, 5),
			wantExact:        true,
		},
		{
			name:          "unsupported exact match rejected",
			driverVersion: nvconf.NewDriverVersion(595, 71, 5),
			wantErr:       true,
		},
		{
			name:             "newer patch uses same branch ABI",
			driverVersion:    nvconf.NewDriverVersion(595, 84, 0),
			allowUnsupported: true,
			want:             nvconf.NewDriverVersion(595, 71, 5),
		},
		{
			name:             "newer patch uses latest transition",
			driverVersion:    nvconf.NewDriverVersion(570, 200, 0),
			allowUnsupported: true,
			want:             nvconf.NewDriverVersion(570, 195, 3),
		},
		{
			name:             "older patch does not use newer ABI",
			driverVersion:    nvconf.NewDriverVersion(595, 60, 0),
			allowUnsupported: true,
			wantErr:          true,
		},
		{
			name:             "unknown branch rejected",
			driverVersion:    nvconf.NewDriverVersion(600, 1, 0),
			allowUnsupported: true,
			wantErr:          true,
		},
		{
			name:          "fallback requires opt in",
			driverVersion: nvconf.NewDriverVersion(595, 84, 0),
			wantErr:       true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, exact, err := ResolveDriverABI(test.driverVersion, test.allowUnsupported)
			if (err != nil) != test.wantErr {
				t.Fatalf("ResolveDriverABI() error = %v, wantErr %t", err, test.wantErr)
			}
			if test.wantErr {
				return
			}
			if !got.Equals(test.want) || exact != test.wantExact {
				t.Fatalf("ResolveDriverABI() = (%s, %t), want (%s, %t)", got, exact, test.want, test.wantExact)
			}
		})
	}
}

// TestAllSupportedHashesPresent tests that all the supported versions in nvproxy have hash entries
// in this tool's map. If you're here because of failures run:
// `make sudo TARGETS=//tools/gpu:main ARGS="validate_checksum"`and fix mismatches.
func TestAllSupportedHashesPresent(t *testing.T) {
	Init()
	for version, abi := range abis {
		if !abi.supported {
			continue
		}
		if abi.checksums.X86_64 == "" || abi.checksums.ARM64 == "" {
			t.Errorf("unexpected empty value for driver %q", version.String())
		}
	}
}

// TestABIStructNamesInSync tests that all the supported ioctls in an ABI version are also mapped
// by GetStructNames.
func TestABIStructNamesInSync(t *testing.T) {
	Init()
	for version, abiEntry := range abis {
		t.Run(version.String(), func(t *testing.T) {
			abi := abiEntry.cons()
			info := abi.getInfo()

			for ioctl := range abi.frontendIoctl {
				if _, ok := info.FrontendInfos[ioctl]; !ok {
					t.Errorf("Frontend ioctl %#x not found in struct names for version %s", ioctl, version)
				}
			}
			if len(abi.frontendIoctl) != len(info.FrontendInfos) {
				t.Errorf("Frontend ioctl count mismatch for version %s: %d != %d", version, len(abi.frontendIoctl), len(info.FrontendInfos))
			}
			for ioctl := range abi.uvmIoctl {
				if _, ok := info.UvmInfos[ioctl]; !ok {
					t.Errorf("UVM ioctl %#x not found in struct names for version %s", ioctl, version)
				}
			}
			if len(abi.uvmIoctl) != len(info.UvmInfos) {
				t.Errorf("UVM ioctl count mismatch for version %s: %d != %d", version, len(abi.uvmIoctl), len(info.UvmInfos))
			}
			for ioctl := range abi.controlCmd {
				if _, ok := info.ControlInfos[ioctl]; !ok {
					t.Errorf("Control command %#x not found in struct names for version %s", ioctl, version)
				}
			}
			if len(abi.controlCmd) != len(info.ControlInfos) {
				t.Errorf("Control command count mismatch for version %s: %d != %d", version, len(abi.controlCmd), len(info.ControlInfos))
			}
			for ioctl := range abi.allocationClass {
				if _, ok := info.AllocationInfos[ioctl]; !ok {
					t.Errorf("Alloc class %#x not found in struct names for version %s", ioctl, version)
				}
			}
			if len(abi.allocationClass) != len(info.AllocationInfos) {
				t.Errorf("Alloc class count mismatch for version %s: %d != %d", version, len(abi.allocationClass), len(info.AllocationInfos))
			}
		})
	}
}

// testHandler is a helper function to test an ioctl handler type.
// `handleFn` must call the `Handler`'s `handle` method with the given `Input`.
// `validHandler` must accept `CapCompute` and return 42.
// `validInput` must be a valid input for the handler that enables `CapCompute`.
// `invalidInput` must not enable `CapCompute`.
func testHandler[Handler, Input any](
	t *testing.T,
	handleFn func(Handler, Input) (uintptr, error),
	validHandler Handler,
	validInput, invalidInput Input,
) {
	t.Helper()
	for _, test := range []struct {
		name       string
		handler    Handler
		input      Input
		wantResult uintptr
		wantErr    error
	}{
		{
			name:       "valid",
			handler:    validHandler,
			input:      validInput,
			wantResult: 42,
		},
		{
			name:    "undefined handler",
			wantErr: &errUndefinedHandler,
		},
		{
			name:    "missing capability",
			handler: validHandler,
			input:   invalidInput,
			wantErr: &errMissingCapability,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := handleFn(test.handler, test.input)
			if err != test.wantErr {
				t.Errorf("handle returned err=%v wantErr=%t", err, test.wantErr)
			}
			if got != test.wantResult {
				t.Errorf("handle returned got=%v want=%v", got, test.wantResult)
			}
		})
	}
}

func TestHandlers(t *testing.T) {
	capComputeNVP := &nvproxy{
		capsEnabled: nvconf.CapCompute,
	}
	capComputeState := &frontendIoctlState{
		fd: &frontendFD{
			dev: &frontendDevice{nvp: capComputeNVP},
		},
	}
	capUtilityNVP := &nvproxy{
		capsEnabled: nvconf.CapUtility,
	}
	capUtilityState := &frontendIoctlState{
		fd: &frontendFD{
			dev: &frontendDevice{nvp: capUtilityNVP},
		},
	}
	capCompute := nvconf.CapCompute
	t.Run("frontend", func(t *testing.T) {
		testHandler(
			t,
			func(handler frontendIoctlHandler, fi *frontendIoctlState) (uintptr, error) {
				return handler.handle(fi)
			},
			feHandler(func(*frontendIoctlState) (uintptr, error) {
				return 42, nil
			}, capCompute),
			capComputeState,
			capUtilityState,
		)
	})
	t.Run("control command", func(t *testing.T) {
		type controlCmdInput struct {
			fi     *frontendIoctlState
			params *nvgpu.NVOS54_PARAMETERS
		}
		testHandler(
			t,
			func(handler controlCmdHandler, input controlCmdInput) (uintptr, error) {
				return handler.handle(input.fi, input.params)
			},
			ctrlHandler(func(*frontendIoctlState, *nvgpu.NVOS54_PARAMETERS) (uintptr, error) {
				return 42, nil
			}, capCompute),
			controlCmdInput{fi: capComputeState},
			controlCmdInput{fi: capUtilityState},
		)
	})
	t.Run("allocation class", func(t *testing.T) {
		type allocClassInput struct {
			fi          *frontendIoctlState
			ioctlParams *nvgpu.NVOS64_PARAMETERS
			isNVOS64    bool
		}
		testHandler(
			t,
			func(handler allocationClassHandler, input allocClassInput) (uintptr, error) {
				return handler.handle(input.fi, input.ioctlParams, input.isNVOS64)
			},
			allocHandler(func(*frontendIoctlState, *nvgpu.NVOS64_PARAMETERS, bool) (uintptr, error) {
				return 42, nil
			}, capCompute),
			allocClassInput{fi: capComputeState},
			allocClassInput{fi: capUtilityState},
		)
	})
	t.Run("uvm", func(t *testing.T) {
		testHandler(
			t,
			func(handler uvmIoctlHandler, ui *uvmIoctlState) (uintptr, error) {
				return handler.handle(ui)
			},
			uvmHandler(func(*uvmIoctlState) (uintptr, error) {
				return 42, nil
			}, capCompute),
			&uvmIoctlState{
				fd: &uvmFD{
					dev: &uvmDevice{nvp: capComputeNVP},
				},
			},
			&uvmIoctlState{
				fd: &uvmFD{
					dev: &uvmDevice{nvp: capUtilityNVP},
				},
			},
		)
	})
}

// TestFilterCapabilities loosely verifies that the seccomp filters have the
// expected number of entries relative to the capabilities that are enabled
// by comparing them against what the ABI handlers would suggest.
// This also acts as a useful reminder to keep the seccomp filters in sync
// with the ABI handers.
func TestFilterCapabilities(t *testing.T) {
	var (
		// Set of frontend ioctls that nvproxy accepts but does not forward to the
		// host.
		nonForwardedFrontendIoctls = map[uint32]struct{}{
			nvgpu.NV_ESC_NUMA_INFO: struct{}{},
		}

		// Set of frontend ioctls that nvproxy makes but does not accept from the
		// application.
		nvproxyOnlyFrontendIoctls = map[uint32]struct{}{ /* Empty right now. */ }

		// Set of UVM ioctls that nvproxy accepts but does not forward to the host.
		nonForwardedUVMIoctls = map[uint32]struct{}{ /* Empty right now. */ }

		// Set of UVM ioctls that nvproxy makes but does not accept from the
		// application.
		nvproxyOnlyUVMIoctls = map[uint32]struct{}{
			// UVM_TOOLS_READ_PROCESS_MEMORY is manually invoked by
			// nvproxy when handling reads for UVM memory-mapped data.
			nvgpu.UVM_TOOLS_READ_PROCESS_MEMORY: struct{}{},
			// Similar deal for writing to UVM memory-mapped data.
			nvgpu.UVM_TOOLS_WRITE_PROCESS_MEMORY: struct{}{},
		}
	)

	// Build list of interesting capability sets.
	capSets := []nvconf.DriverCaps{
		0,
		nvconf.ValidCapabilities,
		nvconf.SupportedDriverCaps,
		nvconf.DefaultDriverCaps,
	}
	for _, capName := range strings.Split(nvconf.ValidCapabilities.String(), ",") {
		individualCap, _, err := nvconf.DriverCapsFromString(capName)
		if err != nil {
			t.Fatalf("nvconf.DriverCapsFromString(%q) failed: %v", capName, err)
		}
		capSets = append(capSets, individualCap)
	}
	capSets = append(capSets, nvconf.PopularCapabilitySets()...)

	// Build all the ABIs.
	Init()
	allAbis := make(map[string]*driverABI, len(abis))
	for version, abiEntry := range abis {
		allAbis[version.String()] = abiEntry.cons()
	}

	// Check that the filters are correct for each capability set.
	// Dedupe the capability sets to avoid redundant tests.
	tried := make(map[nvconf.DriverCaps]struct{}, len(capSets))
	for _, caps := range capSets {
		if _, ok := tried[caps]; ok {
			continue
		}
		tried[caps] = struct{}{}
		testName := caps.String()
		if testName == "" {
			testName = "no_capabilities"
		}
		t.Run(testName, func(t *testing.T) {
			frontendIoctls := map[uint32]struct{}{}
			uvmIoctls := map[uint32]struct{}{}
			if caps != 0 {
				for frontendIoctl := range nvproxyOnlyFrontendIoctls {
					frontendIoctls[frontendIoctl] = struct{}{}
				}
				for uvmIoctl := range nvproxyOnlyUVMIoctls {
					uvmIoctls[uvmIoctl] = struct{}{}
				}
				for _, abi := range allAbis {
					for ioctl, feHandler := range abi.frontendIoctl {
						if _, nonForwarded := nonForwardedFrontendIoctls[ioctl]; nonForwarded {
							continue
						}
						if feHandler.capSet&caps != 0 {
							frontendIoctls[ioctl] = struct{}{}
						}
					}
					for ioctl, uvmHandler := range abi.uvmIoctl {
						if _, nonForwarded := nonForwardedUVMIoctls[ioctl]; nonForwarded {
							continue
						}
						if uvmHandler.capSet&caps != 0 {
							uvmIoctls[ioctl] = struct{}{}
						}
					}
				}
			}
			wantFrontendIoctls := len(frontendIoctls)
			if gotFrontendIoctls := len(frontendIoctlFilters(caps)); gotFrontendIoctls != wantFrontendIoctls {
				t.Errorf("frontendIoctlFilters(%q) returned %d frontend ioctls, expected %d", caps.String(), gotFrontendIoctls, wantFrontendIoctls)
			}
			wantUvmIoctls := len(uvmIoctls)
			if gotUvmIoctls := len(uvmIoctlFilters(caps)); gotUvmIoctls != wantUvmIoctls {
				t.Errorf("uvmIoctlFilters(%q) returned %d UVM ioctls, expected %d", caps.String(), gotUvmIoctls, wantUvmIoctls)
			}
			if t.Failed() {
				return
			}
			// Check that the total adds up too.
			ioctlRules := Filters(caps).Get(unix.SYS_IOCTL)
			if ioctlRules == nil {
				t.Fatalf("Filters(%q) returned no SYS_IOCTL rules", caps.String())
			}
			ioctlOr, isOr := ioctlRules.(seccomp.Or)
			if !isOr {
				t.Fatalf("Filters(%q) returned a non-Or rule for SYS_IOCTL: %v (type: %T)", caps.String(), ioctlRules, ioctlRules)
			}
			wantTotalIoctls := wantFrontendIoctls + wantUvmIoctls
			if gotTotalIoctls := len(ioctlOr); gotTotalIoctls != wantTotalIoctls {
				t.Errorf("Filters(%q) returned %d total ioctl rules, expected %d", caps.String(), gotTotalIoctls, wantTotalIoctls)
			}
		})
	}
}
