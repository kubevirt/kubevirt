package libvirt

import (
	"encoding/binary"
	"fmt"
	"math"
)

// buf is a big-endian XDR buffer, as libvirt's remote protocol uses it.
type buf struct {
	b []byte
	i int
}

func (e *buf) u32(v uint32) { e.b = binary.BigEndian.AppendUint32(e.b, v) }
func (e *buf) u64(v uint64) { e.b = binary.BigEndian.AppendUint64(e.b, v) }
func (e *buf) i32(v int32)  { e.u32(uint32(v)) }
func (e *buf) i64(v int64)  { e.u64(uint64(v)) }

func (e *buf) f64(v float64) { e.u64(math.Float64bits(v)) }

func (e *buf) bytes(p []byte) {
	e.u32(uint32(len(p)))
	e.raw(p)
}

func (e *buf) raw(p []byte) {
	e.b = append(e.b, p...)
	if pad := (4 - len(p)%4) % 4; pad != 0 {
		e.b = append(e.b, make([]byte, pad)...)
	}
}

func (e *buf) str(s string) { e.bytes([]byte(s)) }

// optStr encodes a libvirt remote_string. A nil pointer is the XDR null.
func (e *buf) optStr(s *string) {
	if s == nil {
		e.u32(0)
		return
	}
	e.u32(1)
	e.str(*s)
}

func (e *buf) optDomain(d *Domain) {
	if d == nil {
		e.u32(0)
		return
	}
	e.u32(1)
	e.domain(*d)
}

func (e *buf) domain(d Domain) {
	e.str(d.Name)
	e.raw(d.UUID[:])
	e.i32(d.ID)
}

func (e *buf) params(ps []Param) error {
	e.u32(uint32(len(ps)))
	for _, p := range ps {
		if err := e.param(p); err != nil {
			return err
		}
	}
	return nil
}

func (e *buf) param(p Param) error {
	e.str(p.Field)
	switch v := p.Value.(type) {
	case int32:
		e.u32(paramInt)
		e.i32(v)
	case uint32:
		e.u32(paramUint)
		e.u32(v)
	case int64:
		e.u32(paramInt64)
		e.i64(v)
	case uint64:
		e.u32(paramUint64)
		e.u64(v)
	case float64:
		e.u32(paramDouble)
		e.f64(v)
	case bool:
		e.u32(paramBool)
		if v {
			e.i32(1)
		} else {
			e.i32(0)
		}
	case string:
		e.u32(paramString)
		e.str(v)
	default:
		return fmt.Errorf("libvirt: unsupported typed parameter %T for %s", p.Value, p.Field)
	}
	return nil
}

func (d *buf) need(n int) error {
	if d.i+n > len(d.b) {
		return fmt.Errorf("libvirt: short XDR payload, need %d at %d of %d", n, d.i, len(d.b))
	}
	return nil
}

func (d *buf) u32d() (uint32, error) {
	if err := d.need(4); err != nil {
		return 0, err
	}
	v := binary.BigEndian.Uint32(d.b[d.i:])
	d.i += 4
	return v, nil
}

func (d *buf) u64d() (uint64, error) {
	if err := d.need(8); err != nil {
		return 0, err
	}
	v := binary.BigEndian.Uint64(d.b[d.i:])
	d.i += 8
	return v, nil
}

func (d *buf) i32d() (int32, error) {
	v, err := d.u32d()
	return int32(v), err
}

func (d *buf) bytesd() ([]byte, error) {
	n, err := d.u32d()
	if err != nil {
		return nil, err
	}
	if err := d.need(int(n)); err != nil {
		return nil, err
	}
	out := append([]byte(nil), d.b[d.i:d.i+int(n)]...)
	d.i += int(n)
	if pad := (4 - int(n)%4) % 4; pad != 0 {
		if err := d.need(pad); err != nil {
			return nil, err
		}
		d.i += pad
	}
	return out, nil
}

func (d *buf) strd() (string, error) {
	b, err := d.bytesd()
	return string(b), err
}

func (d *buf) optStrd() (string, bool, error) {
	present, err := d.u32d()
	if err != nil || present == 0 {
		return "", false, err
	}
	s, err := d.strd()
	return s, true, err
}

func (d *buf) fixed(n int) ([]byte, error) {
	if err := d.need(n); err != nil {
		return nil, err
	}
	out := append([]byte(nil), d.b[d.i:d.i+n]...)
	d.i += n
	if pad := (4 - n%4) % 4; pad != 0 {
		if err := d.need(pad); err != nil {
			return nil, err
		}
		d.i += pad
	}
	return out, nil
}

func (d *buf) domaind() (Domain, error) {
	name, err := d.strd()
	if err != nil {
		return Domain{}, err
	}
	id, err := d.fixed(16)
	if err != nil {
		return Domain{}, err
	}
	num, err := d.i32d()
	if err != nil {
		return Domain{}, err
	}
	dom := Domain{Name: name, ID: num}
	copy(dom.UUID[:], id)
	return dom, nil
}

func (d *buf) paramsd() ([]Param, error) {
	n, err := d.u32d()
	if err != nil {
		return nil, err
	}
	out := make([]Param, 0, n)
	for range n {
		p, err := d.paramd()
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func (d *buf) paramd() (Param, error) {
	field, err := d.strd()
	if err != nil {
		return Param{}, err
	}
	kind, err := d.u32d()
	if err != nil {
		return Param{}, err
	}
	var value any
	switch kind {
	case paramInt:
		value, err = d.i32d()
	case paramUint:
		value, err = d.u32d()
	case paramInt64:
		v, e := d.u64d()
		value, err = int64(v), e
	case paramUint64:
		value, err = d.u64d()
	case paramDouble:
		v, e := d.u64d()
		value, err = math.Float64frombits(v), e
	case paramBool:
		v, e := d.i32d()
		value, err = v != 0, e
	case paramString:
		value, err = d.strd()
	default:
		return Param{}, fmt.Errorf("libvirt: unknown typed parameter kind %d", kind)
	}
	if err != nil {
		return Param{}, err
	}
	return Param{Field: field, Value: value}, nil
}

const (
	paramInt    = 1
	paramUint   = 2
	paramInt64  = 3
	paramUint64 = 4
	paramDouble = 5
	paramBool   = 6
	paramString = 7
)
