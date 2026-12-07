package join

import (
	"encoding/binary"
	"errors"
)

// Minimal protobuf wire format support. Uncloud messages that are only passed
// along (MachineInfo, store version entries) are kept as raw bytes, so fields
// added by newer Uncloud versions survive untouched.

type field struct {
	num   int
	bytes []byte // wire type 2
	value uint64 // wire type 0
}

var errProto = errors.New("malformed protobuf message")

func parse(b []byte) ([]field, error) {
	var out []field
	for len(b) > 0 {
		tag, n := binary.Uvarint(b)
		if n <= 0 || tag>>3 == 0 {
			return nil, errProto
		}
		b = b[n:]
		f := field{num: int(tag >> 3)}
		switch tag & 7 {
		case 0:
			v, n := binary.Uvarint(b)
			if n <= 0 {
				return nil, errProto
			}
			f.value, b = v, b[n:]
		case 1:
			if len(b) < 8 {
				return nil, errProto
			}
			b = b[8:]
		case 2:
			l, n := binary.Uvarint(b)
			if n <= 0 || l > uint64(len(b)-n) {
				return nil, errProto
			}
			f.bytes, b = b[n:n+int(l)], b[n+int(l):]
		case 5:
			if len(b) < 4 {
				return nil, errProto
			}
			b = b[4:]
		default:
			return nil, errProto
		}
		out = append(out, f)
	}
	return out, nil
}

// get returns the last value of a singular field, as protobuf requires.
func get(fs []field, num int) (out []byte) {
	for _, f := range fs {
		if f.num == num {
			out = f.bytes
		}
	}
	return out
}

func putBytes(b []byte, num int, v []byte) []byte {
	b = binary.AppendUvarint(b, uint64(num)<<3|2)
	b = binary.AppendUvarint(b, uint64(len(v)))
	return append(b, v...)
}

func putUint(b []byte, num int, v uint64) []byte {
	if v == 0 {
		return b
	}
	b = binary.AppendUvarint(b, uint64(num)<<3)
	return binary.AppendUvarint(b, v)
}
