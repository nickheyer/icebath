package sherpa

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"google.golang.org/protobuf/encoding/protowire"
)

// Model describes metadata, input tensors, and weight quantization in an ONNX model file.
type Model struct {
	// Metadata contains the file's metadata_props entries.
	Metadata map[string]string
	// Inputs lists graph inputs in file order, excluding initializer weights.
	Inputs []Tensor
	// Quantized is true when 8-bit integer weight bytes exceed all other weight types.
	Quantized bool
}

// Tensor describes one graph input tensor; -1 indicates an open dimension.
type Tensor struct {
	Name string
	Dims []int64
}

// Last returns the tensor's last dimension, or 0 if unspecified or open.
func (t Tensor) Last() int64 {
	if len(t.Dims) == 0 || t.Dims[len(t.Dims)-1] < 0 {
		return 0
	}
	return t.Dims[len(t.Dims)-1]
}

// Field numbers in onnx.proto.
const (
	modelGraph    = 7
	modelMetadata = 14
	entryKey      = 1
	entryValue    = 2
	graphWeight   = 5
	graphInput    = 11
	valueName     = 1
	valueType     = 2
	typeTensor    = 1
	tensorShape   = 2
	shapeDim      = 1
	dimValue      = 1
	weightType    = 2
	weightName    = 8
	weightUint8   = 2
	weightInt8    = 3
)

// weightData lists tensor data field numbers for float, int32, int64, raw, double, and uint64.
var weightData = sync.OnceValue(func() map[protowire.Number]bool {
	return map[protowire.Number]bool{4: true, 5: true, 7: true, 9: true, 10: true, 11: true}
})

// ReadModel parses metadata and input shapes from an ONNX file without loading weight data.
func ReadModel(path string) (Model, error) {
	f, err := os.Open(path)
	if err != nil {
		return Model{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Model{}, err
	}
	model := Model{Metadata: map[string]string{}}
	top := span{r: f, end: info.Size()}
	for top.at < top.end {
		field, err := top.next()
		if err != nil {
			return Model{}, fmt.Errorf("%s is not an ONNX model file: %w", path, err)
		}
		switch field.num {
		case modelMetadata:
			key, value, err := field.inner.entry()
			if err != nil {
				return Model{}, fmt.Errorf("%s has unreadable metadata: %w", path, err)
			}
			model.Metadata[key] = value
		case modelGraph:
			if err := field.inner.graph(&model); err != nil {
				return Model{}, fmt.Errorf("%s has an unreadable graph: %w", path, err)
			}
		}
	}
	return model, nil
}

// span represents a byte range containing protobuf fields.
type span struct {
	r       io.ReaderAt
	at, end int64
}

// field represents a decoded protobuf field.
type field struct {
	num   protowire.Number
	typ   protowire.Type
	value uint64
	inner span
}

var errTruncated = errors.New("unexpected end of data inside field")

func (s *span) varint() (uint64, error) {
	var buf [binary.MaxVarintLen64]byte
	n, err := s.r.ReadAt(buf[:min(int64(len(buf)), s.end-s.at)], s.at)
	if n == 0 {
		if err == nil || errors.Is(err, io.EOF) {
			err = errTruncated
		}
		return 0, err
	}
	value, used := protowire.ConsumeVarint(buf[:n])
	if used < 0 {
		return 0, protowire.ParseError(used)
	}
	s.at += int64(used)
	return value, nil
}

func (s *span) next() (field, error) {
	tag, err := s.varint()
	if err != nil {
		return field{}, err
	}
	f := field{}
	f.num, f.typ = protowire.DecodeTag(tag)
	switch f.typ {
	case protowire.VarintType:
		f.value, err = s.varint()
	case protowire.Fixed32Type:
		if s.end < s.at || s.end-s.at < 4 {
			return field{}, errTruncated
		}
		s.at += 4
	case protowire.Fixed64Type:
		if s.end < s.at || s.end-s.at < 8 {
			return field{}, errTruncated
		}
		s.at += 8
	case protowire.BytesType:
		var n uint64
		if n, err = s.varint(); err == nil {
			if s.end < s.at || n > uint64(s.end-s.at) {
				return field{}, errTruncated
			}
			next := s.at + int64(n)
			f.inner = span{r: s.r, at: s.at, end: next}
			s.at = next
		}
	default:
		return field{}, fmt.Errorf("unsupported wire type %d", f.typ)
	}
	if err == nil && s.at > s.end {
		err = errTruncated
	}
	return f, err
}

// text reads the span as a UTF-8 string up to 1 MiB.
func (s span) text() (string, error) {
	if s.end-s.at > 1<<20 {
		return "", errors.New("text field exceeds 1 MiB")
	}
	buf := make([]byte, s.end-s.at)
	if _, err := s.r.ReadAt(buf, s.at); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return string(buf), nil
}

func (s span) entry() (key, value string, err error) {
	for s.at < s.end {
		f, err := s.next()
		if err != nil {
			return "", "", err
		}
		switch f.num {
		case entryKey:
			key, err = f.inner.text()
		case entryValue:
			value, err = f.inner.text()
		}
		if err != nil {
			return "", "", err
		}
	}
	return key, value, nil
}

func (s span) graph(model *Model) error {
	weights := map[string]bool{}
	bytesByType := map[uint64]int64{}
	var inputs []Tensor
	for s.at < s.end {
		f, err := s.next()
		if err != nil {
			return err
		}
		switch f.num {
		case graphWeight:
			name, kind, size, err := f.inner.weight()
			if err != nil {
				return err
			}
			weights[name] = true
			bytesByType[kind] += size
		case graphInput:
			tensor, err := f.inner.value()
			if err != nil {
				return err
			}
			inputs = append(inputs, tensor)
		}
	}
	for _, tensor := range inputs {
		if !weights[tensor.Name] {
			model.Inputs = append(model.Inputs, tensor)
		}
	}
	integers := bytesByType[weightInt8] + bytesByType[weightUint8]
	for kind, size := range bytesByType {
		if kind != weightInt8 && kind != weightUint8 && size >= integers {
			return nil
		}
	}
	model.Quantized = integers > 0
	return nil
}

// weight reads a stored tensor's name, type, and data size without loading the weights.
func (s span) weight() (name string, kind uint64, size int64, err error) {
	weights := weightData()
	for s.at < s.end {
		f, err := s.next()
		if err != nil {
			return "", 0, 0, err
		}
		switch f.num {
		case weightType:
			kind = f.value
		case weightName:
			if name, err = f.inner.text(); err != nil {
				return "", 0, 0, err
			}
		default:
			if weights[f.num] {
				size += f.inner.end - f.inner.at
			}
		}
	}
	return name, kind, size, nil
}

func (s span) value() (Tensor, error) {
	var tensor Tensor
	for s.at < s.end {
		f, err := s.next()
		if err != nil {
			return Tensor{}, err
		}
		switch f.num {
		case valueName:
			if tensor.Name, err = f.inner.text(); err != nil {
				return Tensor{}, err
			}
		case valueType:
			if tensor.Dims, err = f.inner.dims(); err != nil {
				return Tensor{}, err
			}
		}
	}
	return tensor, nil
}

// dims reads tensor dimensions from a TypeProto message, returning nil if absent.
func (s span) dims() ([]int64, error) {
	for s.at < s.end {
		f, err := s.next()
		if err != nil {
			return nil, err
		}
		if f.num != typeTensor {
			continue
		}
		tensor := f.inner
		for tensor.at < tensor.end {
			g, err := tensor.next()
			if err != nil {
				return nil, err
			}
			if g.num != tensorShape {
				continue
			}
			var dims []int64
			shape := g.inner
			for shape.at < shape.end {
				d, err := shape.next()
				if err != nil {
					return nil, err
				}
				if d.num != shapeDim {
					continue
				}
				dim, fixed := int64(-1), d.inner
				for fixed.at < fixed.end {
					v, err := fixed.next()
					if err != nil {
						return nil, err
					}
					if v.num == dimValue {
						dim = int64(v.value)
					}
				}
				dims = append(dims, dim)
			}
			return dims, nil
		}
	}
	return nil, nil
}
