package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"unsafe"

	"github.com/nickheyer/icebath/v2/internal/speech/native"
)

// A model's tensors are not the shape openWakeWord's are
var errShape = errors.New("unexpected wake word model tensor shape")

// The TensorFlow Lite C functions the pipeline calls
type tflite struct {
	modelCreate  func(path *byte) uintptr
	create       func(model, options uintptr) uintptr
	allocate     func(interpreter uintptr) int32
	invoke       func(interpreter uintptr) int32
	input        func(interpreter uintptr, index int32) uintptr
	output       func(interpreter uintptr, index int32) uintptr
	byteSize     func(tensor uintptr) uintptr
	numDims      func(tensor uintptr) int32
	dim          func(tensor uintptr, index int32) int32
	resize       func(interpreter uintptr, index int32, dims *int32, numDims int32) int32
	copyFrom     func(tensor uintptr, data unsafe.Pointer, size uintptr) int32
	copyTo       func(tensor uintptr, data unsafe.Pointer, size uintptr) int32
	deleteInterp func(interpreter uintptr)
	deleteModel  func(model uintptr)
}

// library binds the tensorflowlite_c library that pyopen-wakeword ships: in its lib folder, otherwise in this platform's build folder beside
// it. Its symbols are made global for the delegates it loads
func library(dir string) (*tflite, error) {
	own := filepath.Join(dir, "lib")
	path := first(own)
	if path == "" {
		goos := runtime.GOOS
		if goos == "android" {
			goos = "linux"
		}
		switch goos + "/" + runtime.GOARCH {
		case "linux/amd64", "linux/arm64", "windows/amd64", "darwin/arm64":
		default:
			return nil, fmt.Errorf("openWakeWord can't run here, because TensorFlow Lite has no build for %s/%s.", runtime.GOOS, runtime.GOARCH)
		}
		platform := filepath.Join(filepath.Dir(filepath.Clean(dir)), "lib", goos+"_"+runtime.GOARCH)
		if path = first(platform); path == "" {
			return nil, fmt.Errorf("The TensorFlow Lite library of openWakeWord is in neither %s nor %s. Install openWakeWord again in %s.", own,
				platform, place)
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if bound, ok := libraries.Load(abs); ok {
		return bound.(*tflite), nil
	}
	lib, err := native.Open(abs, true)
	if err != nil {
		return nil, err
	}
	t := &tflite{}
	if err := lib.BindAll(map[string]any{"TfLiteModelCreateFromFile": &t.modelCreate, "TfLiteInterpreterCreate": &t.create,
		"TfLiteInterpreterAllocateTensors": &t.allocate, "TfLiteInterpreterInvoke": &t.invoke, "TfLiteInterpreterGetInputTensor": &t.input,
		"TfLiteInterpreterGetOutputTensor": &t.output, "TfLiteTensorByteSize": &t.byteSize, "TfLiteTensorNumDims": &t.numDims, "TfLiteTensorDim": &t.dim,
		"TfLiteInterpreterResizeInputTensor": &t.resize, "TfLiteTensorCopyFromBuffer": &t.copyFrom, "TfLiteTensorCopyToBuffer": &t.copyTo,
		"TfLiteInterpreterDelete": &t.deleteInterp, "TfLiteModelDelete": &t.deleteModel}); err != nil {
		return nil, err
	}
	bound, _ := libraries.LoadOrStore(abs, t)
	return bound.(*tflite), nil
}

// libraries binds each library file once per process, because listing the bundled models and listening both load it.
var libraries sync.Map

// first returns a folder's first tensorflowlite_c library file
func first(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if ok, _ := filepath.Match("*tensorflowlite_c.*", entry.Name()); ok && !entry.IsDir() {
			return filepath.Join(dir, entry.Name())
		}
	}
	return ""
}

// Names of the TensorFlow Lite statuses
var statuses = []string{"", "error", "delegate error", "application error", "delegate data not found", "delegate data write error",
	"delegate data read error", "unresolved ops", "cancelled", "output shape not known"}

// stage is one pipeline model, loaded into an interpreter with its input sized
type stage struct {
	t                  *tflite
	path               string
	model, interpreter uintptr
	in, out            uintptr
	buffer             []float32
}

func newStage(t *tflite, path string, shape []int32) (*stage, error) {
	s := &stage{t: t, path: path}
	held := native.CString(path)
	s.model = t.modelCreate(&held[0])
	runtime.KeepAlive(held)
	if s.model == 0 {
		return nil, s.failed("TfLiteModelCreateFromFile", 0)
	}
	if s.interpreter = t.create(s.model, 0); s.interpreter == 0 {
		s.release()
		return nil, s.failed("TfLiteInterpreterCreate", 0)
	}
	if len(shape) > 0 {
		if status := t.resize(s.interpreter, 0, unsafe.SliceData(shape), int32(len(shape))); status != 0 {
			s.release()
			return nil, s.failed("TfLiteInterpreterResizeInputTensor", status)
		}
	}
	if status := t.allocate(s.interpreter); status != 0 {
		s.release()
		return nil, s.failed("TfLiteInterpreterAllocateTensors", status)
	}
	if s.in = t.input(s.interpreter, 0); s.in == 0 {
		s.release()
		return nil, s.failed("TfLiteInterpreterGetInputTensor", 0)
	}
	if s.out = t.output(s.interpreter, 0); s.out == 0 {
		s.release()
		return nil, s.failed("TfLiteInterpreterGetOutputTensor", 0)
	}
	return s, nil
}

// failed returns a call's failure: a NULL answer, or a status
func (s *stage) failed(function string, status int32) error {
	if status == 0 {
		return fmt.Errorf("%s: %s returned NULL", s.path, function)
	}
	text := s.path + ": " + function + " failed with status " + strconv.Itoa(int(status))
	if status > 0 && int(status) < len(statuses) {
		text += " (" + statuses[status] + ")"
	}
	return errors.New(text)
}

func (s *stage) shape(detail string) error { return fmt.Errorf("%s: %w: %s", s.path, errShape, detail) }

func (s *stage) open() bool { return s != nil && s.interpreter != 0 && s.model != 0 }

func (s *stage) release() {
	if s == nil {
		return
	}
	if s.interpreter != 0 {
		s.t.deleteInterp(s.interpreter)
		s.interpreter = 0
	}
	if s.model != 0 {
		s.t.deleteModel(s.model)
		s.model = 0
	}
	s.in, s.out = 0, 0
}

// probe returns a model's first input rank, read before any tensor is allocated, and its output's float32 value count at the model's own
// shapes, 0 when the model can't allocate its tensors at those shapes.
func probe(t *tflite, path string) (rank, outputs int, err error) {
	held := native.CString(path)
	model := t.modelCreate(&held[0])
	runtime.KeepAlive(held)
	if model == 0 {
		return 0, 0, fmt.Errorf("%s: TfLiteModelCreateFromFile returned NULL", path)
	}
	defer t.deleteModel(model)
	interpreter := t.create(model, 0)
	if interpreter == 0 {
		return 0, 0, fmt.Errorf("%s: TfLiteInterpreterCreate returned NULL", path)
	}
	defer t.deleteInterp(interpreter)
	in := t.input(interpreter, 0)
	if in == 0 {
		return 0, 0, fmt.Errorf("%s: TfLiteInterpreterGetInputTensor returned NULL", path)
	}
	rank = int(t.numDims(in))
	if t.allocate(interpreter) == 0 {
		if out := t.output(interpreter, 0); out != 0 {
			outputs = int(t.byteSize(out) / 4)
		}
	}
	return rank, outputs, nil
}

// outputs returns the output tensor's float32 value count.
func (s *stage) outputs() int { return int(s.t.byteSize(s.out) / 4) }

// expect refuses an input tensor with another size than the values
func (s *stage) expect(values int) error {
	if size := s.t.byteSize(s.in); size != uintptr(values)*4 {
		return s.shape(fmt.Sprintf("input tensor has %d bytes, want %d float32 values", size, values))
	}
	return nil
}

// Runs the model on the input, its output valid until the next run
func (s *stage) run(in []float32) ([]float32, error) {
	if status := s.t.copyFrom(s.in, unsafe.Pointer(unsafe.SliceData(in)), uintptr(len(in))*4); status != 0 {
		return nil, s.failed("TfLiteTensorCopyFromBuffer", status)
	}
	if status := s.t.invoke(s.interpreter); status != 0 {
		return nil, s.failed("TfLiteInterpreterInvoke", status)
	}
	size := s.t.byteSize(s.out)
	if size == 0 || size%4 != 0 {
		return nil, s.shape(fmt.Sprintf("output tensor has %d bytes, not whole float32 values", size))
	}
	n := int(size / 4)
	if cap(s.buffer) < n {
		s.buffer = make([]float32, n)
	}
	out := s.buffer[:n]
	if status := s.t.copyTo(s.out, unsafe.Pointer(&out[0]), size); status != 0 {
		return nil, s.failed("TfLiteTensorCopyToBuffer", status)
	}
	return out, nil
}

// shift moves values into the end of a buffer and drops its oldest values
func shift(buf, values []float32) {
	if len(values) >= len(buf) {
		copy(buf, values[len(values)-len(buf):])
		return
	}
	copy(buf, buf[len(values):])
	copy(buf[len(buf)-len(values):], values)
}
