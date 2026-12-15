package sherpa

import (
	"context"
	"errors"
	"testing"
)

func TestLoadOnTheOtherDeviceIsADeviceError(t *testing.T) {
	t.Cleanup(func() {
		loaded.Lock()
		loaded.module = nil
		loaded.Unlock()
	})

	// Seed CPU module and verify GPU load returns *DeviceError while CPU load returns the existing module.
	cpu := &Module{gpu: false}
	loaded.Lock()
	loaded.module = cpu
	loaded.Unlock()

	mod, err := Load(context.Background(), nil, nil, true)
	if mod != nil {
		t.Fatalf("Load(gpu=true) with CPU loaded returned non-nil module")
	}
	de, ok := errors.AsType[*DeviceError](err)
	if !ok || de.Loaded != false || de.Wanted != true {
		t.Fatalf("Load(gpu=true) error = %v, want *DeviceError{Loaded:false, Wanted:true}", err)
	}
	wantCPU := "Local speech engine is already running on CPU. Restart icebath to switch to GPU."
	if de.Error() != wantCPU {
		t.Errorf("DeviceError.Error() = %q, want %q", de.Error(), wantCPU)
	}

	got, err := Load(context.Background(), nil, nil, false)
	if err != nil || got != cpu {
		t.Fatalf("Load(gpu=false) = (%p, %v), want (%p, nil)", got, err, cpu)
	}

	// Reverse: seed GPU module and verify CPU load returns *DeviceError while GPU load returns the existing module.
	gpu := &Module{gpu: true}
	loaded.Lock()
	loaded.module = gpu
	loaded.Unlock()

	mod, err = Load(context.Background(), nil, nil, false)
	if mod != nil {
		t.Fatalf("Load(gpu=false) with GPU loaded returned non-nil module")
	}
	de, ok = errors.AsType[*DeviceError](err)
	if !ok || de.Loaded != true || de.Wanted != false {
		t.Fatalf("Load(gpu=false) error = %v, want *DeviceError{Loaded:true, Wanted:false}", err)
	}
	wantGPU := "Local speech engine is already running on GPU. Restart icebath to switch to CPU."
	if de.Error() != wantGPU {
		t.Errorf("DeviceError.Error() = %q, want %q", de.Error(), wantGPU)
	}

	got, err = Load(context.Background(), nil, nil, true)
	if err != nil || got != gpu {
		t.Fatalf("Load(gpu=true) = (%p, %v), want (%p, nil)", got, err, gpu)
	}
}
