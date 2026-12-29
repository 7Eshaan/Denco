package bencode

import (
	"fmt"
	"slices"
	"strconv"
)

// Encode serialises v into canonical bencode (dictionary keys sorted).
//
// Supported types: int, int64, uint32, string, []byte, []any, []string,
// map[string]any, map[string]string and Raw.
func Encode(v any) ([]byte, error) {
	buf := make([]byte, 0, 128)
	return appendValue(buf, v)
}

// Raw is already-encoded bencode that Encode copies through verbatim.
// Useful for embedding an original info dictionary without re-encoding it.
type Raw []byte

func appendValue(dst []byte, v any) ([]byte, error) {
	switch x := v.(type) {
	case int:
		return appendInt(dst, int64(x)), nil
	case int64:
		return appendInt(dst, x), nil
	case uint32:
		return appendInt(dst, int64(x)), nil
	case string:
		return appendString(dst, x), nil
	case []byte:
		return appendBytes(dst, x), nil
	case Raw:
		return append(dst, x...), nil
	case []string:
		dst = append(dst, 'l')
		for _, s := range x {
			dst = appendString(dst, s)
		}
		return append(dst, 'e'), nil
	case []any:
		dst = append(dst, 'l')
		var err error
		for _, item := range x {
			if dst, err = appendValue(dst, item); err != nil {
				return nil, err
			}
		}
		return append(dst, 'e'), nil
	case map[string]string:
		dst = append(dst, 'd')
		var stack [8]string
		for _, k := range sortedKeys(x, stack[:0]) {
			dst = appendString(dst, k)
			dst = appendString(dst, x[k])
		}
		return append(dst, 'e'), nil
	case map[string]any:
		dst = append(dst, 'd')
		var stack [8]string
		var err error
		for _, k := range sortedKeys(x, stack[:0]) {
			dst = appendString(dst, k)
			if dst, err = appendValue(dst, x[k]); err != nil {
				return nil, fmt.Errorf("key %q: %w", k, err)
			}
		}
		return append(dst, 'e'), nil
	default:
		return nil, fmt.Errorf("bencode: cannot encode type %T", v)
	}
}

func appendInt(dst []byte, n int64) []byte {
	dst = append(dst, 'i')
	dst = strconv.AppendInt(dst, n, 10)
	return append(dst, 'e')
}

func appendString(dst []byte, s string) []byte {
	dst = strconv.AppendInt(dst, int64(len(s)), 10)
	dst = append(dst, ':')
	return append(dst, s...)
}

func appendBytes(dst, b []byte) []byte {
	dst = strconv.AppendInt(dst, int64(len(b)), 10)
	dst = append(dst, ':')
	return append(dst, b...)
}

// sortedKeys returns map keys in raw byte order, as BEP 3 requires.
// buf lets small dictionaries (such as KRPC packets) sort on the stack.
func sortedKeys[V any](m map[string]V, buf []string) []string {
	keys := buf
	if len(m) > cap(keys) {
		keys = make([]string, 0, len(m))
	}
	for k := range m {
		keys = append(keys, k)
	}
	if len(keys) <= 8 {
		for i := 1; i < len(keys); i++ {
			k := keys[i]
			j := i - 1
			for j >= 0 && keys[j] > k {
				keys[j+1] = keys[j]
				j--
			}
			keys[j+1] = k
		}
		return keys
	}
	slices.Sort(keys)
	return keys
}
