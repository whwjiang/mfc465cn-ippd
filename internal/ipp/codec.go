package ipp

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// IPP Operation IDs (RFC 8011).
const (
	OpPrintJob             uint16 = 0x0002
	OpValidateJob          uint16 = 0x0004
	OpCreateJob            uint16 = 0x0005
	OpSendDocument         uint16 = 0x0006
	OpCancelJob            uint16 = 0x0008
	OpGetJobAttributes     uint16 = 0x0009
	OpGetJobs              uint16 = 0x000A
	OpGetPrinterAttributes uint16 = 0x000B
	OpIdentifyPrinter      uint16 = 0x003C
)

// IPP Status Codes (RFC 8011).
const (
	StatusOK                             uint16 = 0x0000
	StatusOKIgnoredOrSubstituted         uint16 = 0x0001
	StatusClientErrorBadRequest          uint16 = 0x0400
	StatusClientErrorNotFound            uint16 = 0x0406
	StatusClientErrorNotPossible         uint16 = 0x0404
	StatusClientErrorDocumentFormat      uint16 = 0x040A
	StatusClientErrorAttributesOrValues  uint16 = 0x040B
	StatusServerErrorInternal            uint16 = 0x0500
	StatusServerErrorOperationNotSupport uint16 = 0x0501
	StatusServerErrorBusy                uint16 = 0x0507
)

// IPP Delimiter Tags (RFC 8010).
const (
	TagOperationAttributes   byte = 0x01
	TagJobAttributes         byte = 0x02
	TagEndOfAttributes       byte = 0x03
	TagPrinterAttributes     byte = 0x04
	TagUnsupportedAttributes byte = 0x05
)

// IPP Value Tags (RFC 8010).
const (
	TagUnsupported      byte = 0x10
	TagUnknown          byte = 0x12
	TagNoValue          byte = 0x13
	TagInteger          byte = 0x21
	TagBoolean          byte = 0x22
	TagEnum             byte = 0x23
	TagOctetString      byte = 0x30
	TagDateTime         byte = 0x31
	TagResolution       byte = 0x32
	TagRangeOfInteger   byte = 0x33
	TagBegCollection    byte = 0x34
	TagTextWithLang     byte = 0x35
	TagNameWithLang     byte = 0x36
	TagEndCollection    byte = 0x37
	TagTextWithoutLang  byte = 0x41
	TagNameWithoutLang  byte = 0x42
	TagKeyword          byte = 0x44
	TagURI              byte = 0x45
	TagURIScheme        byte = 0x46
	TagCharset          byte = 0x47
	TagNaturalLanguage  byte = 0x48
	TagMimeMediaType    byte = 0x49
	TagMemberAttrName   byte = 0x4A
)

// Resolution represents an IPP resolution value.
type Resolution struct {
	CrossFeed int32
	Feed      int32
	Units     byte // 3 = dots per inch (dpi), 4 = dots per cm
}

// RangeOfInt represents an IPP rangeOfInteger value.
type RangeOfInt struct {
	Lower int32
	Upper int32
}

// Value represents one typed IPP attribute value.
type Value struct {
	Tag        byte
	Raw        []byte
	Collection []Attribute // Populated when Tag == TagBegCollection
}

// Attribute represents a named IPP attribute with one or more values.
type Attribute struct {
	Name   string
	Values []Value
}

// Group represents a tagged group of attributes (Operation, Job, Printer, etc.).
type Group struct {
	Tag        byte
	Attributes []Attribute
}

// Request represents a parsed IPP request header and attribute groups.
// The HTTP body immediately following TagEndOfAttributes remains unread in the caller's reader.
type Request struct {
	VersionMajor byte
	VersionMinor byte
	OperationID  uint16
	RequestID    uint32
	Groups       []Group
}

// Response represents an IPP response to be encoded.
type Response struct {
	VersionMajor byte
	VersionMinor byte
	StatusCode   uint16
	RequestID    uint32
	Groups       []Group
}

// ParseRequest reads an IPP request up to and including TagEndOfAttributes.
// Any document bytes after TagEndOfAttributes remain in r.
func ParseRequest(r io.Reader) (*Request, error) {
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, fmt.Errorf("read IPP header: %w", err)
	}
	req := &Request{
		VersionMajor: hdr[0],
		VersionMinor: hdr[1],
		OperationID:  binary.BigEndian.Uint16(hdr[2:4]),
		RequestID:    binary.BigEndian.Uint32(hdr[4:8]),
	}

	var curGroup *Group
	var one [1]byte
	var lenBuf [2]byte

	readU16 := func() (int, error) {
		if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
			return 0, err
		}
		return int(binary.BigEndian.Uint16(lenBuf[:])), nil
	}

	readBytes := func(n int) ([]byte, error) {
		if n == 0 {
			return nil, nil
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, err
		}
		return b, nil
	}

	// Recursive helper to read a collection after TagBegCollection has been seen.
	var readCollection func() ([]Attribute, error)
	readCollection = func() ([]Attribute, error) {
		var members []Attribute
		for {
			if _, err := io.ReadFull(r, one[:]); err != nil {
				return nil, fmt.Errorf("read collection tag: %w", err)
			}
			tag := one[0]
			nLen, err := readU16()
			if err != nil {
				return nil, err
			}
			if _, err := readBytes(nLen); err != nil {
				return nil, err
			}
			vLen, err := readU16()
			if err != nil {
				return nil, err
			}
			valBytes, err := readBytes(vLen)
			if err != nil {
				return nil, err
			}
			if tag == TagEndCollection {
				return members, nil
			}
			if tag == TagMemberAttrName {
				memberName := string(valBytes)
				// Read the member's first value.
				if _, err := io.ReadFull(r, one[:]); err != nil {
					return nil, err
				}
				mTag := one[0]
				mnLen, err := readU16()
				if err != nil {
					return nil, err
				}
				if _, err := readBytes(mnLen); err != nil {
					return nil, err
				}
				mvLen, err := readU16()
				if err != nil {
					return nil, err
				}
				mvBytes, err := readBytes(mvLen)
				if err != nil {
					return nil, err
				}
				val := Value{Tag: mTag, Raw: mvBytes}
				if mTag == TagBegCollection {
					sub, err := readCollection()
					if err != nil {
						return nil, err
					}
					val.Collection = sub
				}
				members = append(members, Attribute{Name: memberName, Values: []Value{val}})
			} else if len(members) > 0 {
				// Additional value for the preceding member attribute.
				val := Value{Tag: tag, Raw: valBytes}
				if tag == TagBegCollection {
					sub, err := readCollection()
					if err != nil {
						return nil, err
					}
					val.Collection = sub
				}
				last := &members[len(members)-1]
				last.Values = append(last.Values, val)
			}
		}
	}

	for {
		if _, err := io.ReadFull(r, one[:]); err != nil {
			return nil, fmt.Errorf("read IPP tag: %w", err)
		}
		tag := one[0]
		if tag == TagEndOfAttributes {
			return req, nil
		}
		if tag <= 0x0F {
			// Begin new attribute group.
			req.Groups = append(req.Groups, Group{Tag: tag})
			curGroup = &req.Groups[len(req.Groups)-1]
			continue
		}
		if curGroup == nil {
			return nil, fmt.Errorf("attribute value tag %#02x outside any attribute group", tag)
		}
		nLen, err := readU16()
		if err != nil {
			return nil, fmt.Errorf("read attr name length: %w", err)
		}
		nameBytes, err := readBytes(nLen)
		if err != nil {
			return nil, fmt.Errorf("read attr name: %w", err)
		}
		vLen, err := readU16()
		if err != nil {
			return nil, fmt.Errorf("read attr value length: %w", err)
		}
		valBytes, err := readBytes(vLen)
		if err != nil {
			return nil, fmt.Errorf("read attr value: %w", err)
		}

		val := Value{Tag: tag, Raw: valBytes}
		if tag == TagBegCollection {
			col, err := readCollection()
			if err != nil {
				return nil, fmt.Errorf("read collection %q: %w", string(nameBytes), err)
			}
			val.Collection = col
		}

		if nLen > 0 {
			curGroup.Attributes = append(curGroup.Attributes, Attribute{
				Name:   string(nameBytes),
				Values: []Value{val},
			})
		} else {
			if len(curGroup.Attributes) == 0 {
				return nil, fmt.Errorf("additional value with no preceding attribute")
			}
			last := &curGroup.Attributes[len(curGroup.Attributes)-1]
			last.Values = append(last.Values, val)
		}
	}
}

// Encode serializes an IPP Response into its RFC 8010 binary representation.
func (resp *Response) Encode() []byte {
	var buf bytes.Buffer
	buf.WriteByte(resp.VersionMajor)
	buf.WriteByte(resp.VersionMinor)
	_ = binary.Write(&buf, binary.BigEndian, resp.StatusCode)
	_ = binary.Write(&buf, binary.BigEndian, resp.RequestID)

	var writeVal func(name string, v Value)
	writeVal = func(name string, v Value) {
		buf.WriteByte(v.Tag)
		_ = binary.Write(&buf, binary.BigEndian, uint16(len(name)))
		buf.WriteString(name)
		if v.Tag == TagBegCollection {
			_ = binary.Write(&buf, binary.BigEndian, uint16(0))
			for _, m := range v.Collection {
				// Member attribute name.
				buf.WriteByte(TagMemberAttrName)
				_ = binary.Write(&buf, binary.BigEndian, uint16(0))
				_ = binary.Write(&buf, binary.BigEndian, uint16(len(m.Name)))
				buf.WriteString(m.Name)
				for _, mv := range m.Values {
					writeVal("", mv)
				}
			}
			buf.WriteByte(TagEndCollection)
			_ = binary.Write(&buf, binary.BigEndian, uint16(0))
			_ = binary.Write(&buf, binary.BigEndian, uint16(0))
			return
		}
		_ = binary.Write(&buf, binary.BigEndian, uint16(len(v.Raw)))
		buf.Write(v.Raw)
	}

	for _, g := range resp.Groups {
		buf.WriteByte(g.Tag)
		for _, a := range g.Attributes {
			for i, v := range a.Values {
				name := ""
				if i == 0 {
					name = a.Name
				}
				writeVal(name, v)
			}
		}
	}
	buf.WriteByte(TagEndOfAttributes)
	return buf.Bytes()
}

// --- Attribute extraction helpers on Request ---

func (req *Request) findAttr(groupTag byte, name string) (Attribute, bool) {
	for _, g := range req.Groups {
		if groupTag != 0 && g.Tag != groupTag {
			continue
		}
		for _, a := range g.Attributes {
			if a.Name == name {
				return a, true
			}
		}
	}
	return Attribute{}, false
}

// StringAttr returns the first string value of an attribute in the given group (or any group if 0).
func (req *Request) StringAttr(groupTag byte, name string) (string, bool) {
	a, ok := req.findAttr(groupTag, name)
	if !ok || len(a.Values) == 0 {
		return "", false
	}
	v := a.Values[0]
	if v.Tag == TagTextWithLang || v.Tag == TagNameWithLang {
		// Format: u16 langLen, lang, u16 textLen, text
		if len(v.Raw) >= 4 {
			lLen := int(binary.BigEndian.Uint16(v.Raw[0:2]))
			if 2+lLen+2 <= len(v.Raw) {
				tLen := int(binary.BigEndian.Uint16(v.Raw[2+lLen : 4+lLen]))
				if 4+lLen+tLen <= len(v.Raw) {
					return string(v.Raw[4+lLen : 4+lLen+tLen]), true
				}
			}
		}
	}
	return string(v.Raw), true
}

// StringsAttr returns all string values of an attribute in the given group (or any group if 0).
func (req *Request) StringsAttr(groupTag byte, name string) []string {
	a, ok := req.findAttr(groupTag, name)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(a.Values))
	for _, v := range a.Values {
		out = append(out, string(v.Raw))
	}
	return out
}

// IntAttr returns the first integer/enum value of an attribute.
func (req *Request) IntAttr(groupTag byte, name string) (int32, bool) {
	a, ok := req.findAttr(groupTag, name)
	if !ok || len(a.Values) == 0 || len(a.Values[0].Raw) != 4 {
		return 0, false
	}
	return int32(binary.BigEndian.Uint32(a.Values[0].Raw)), true
}

// BoolAttr returns the first boolean value of an attribute.
func (req *Request) BoolAttr(groupTag byte, name string) (bool, bool) {
	a, ok := req.findAttr(groupTag, name)
	if !ok || len(a.Values) == 0 || len(a.Values[0].Raw) != 1 {
		return false, false
	}
	return a.Values[0].Raw[0] != 0, true
}

// CollectionAttr returns the first collection value of an attribute.
func (req *Request) CollectionAttr(groupTag byte, name string) ([]Attribute, bool) {
	a, ok := req.findAttr(groupTag, name)
	if !ok || len(a.Values) == 0 || a.Values[0].Tag != TagBegCollection {
		return nil, false
	}
	return a.Values[0].Collection, true
}

// --- Typed value constructors ---

func StrAttr(tag byte, name string, vals ...string) Attribute {
	vs := make([]Value, len(vals))
	for i, s := range vals {
		vs[i] = Value{Tag: tag, Raw: []byte(s)}
	}
	return Attribute{Name: name, Values: vs}
}

func Int32Attr(tag byte, name string, vals ...int32) Attribute {
	vs := make([]Value, len(vals))
	for i, v := range vals {
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, uint32(v))
		vs[i] = Value{Tag: tag, Raw: b}
	}
	return Attribute{Name: name, Values: vs}
}

func BoolAttrVal(name string, v bool) Attribute {
	b := byte(0)
	if v {
		b = 1
	}
	return Attribute{Name: name, Values: []Value{{Tag: TagBoolean, Raw: []byte{b}}}}
}

func ResolutionAttr(name string, vals ...Resolution) Attribute {
	vs := make([]Value, len(vals))
	for i, r := range vals {
		b := make([]byte, 9)
		binary.BigEndian.PutUint32(b[0:4], uint32(r.CrossFeed))
		binary.BigEndian.PutUint32(b[4:8], uint32(r.Feed))
		b[8] = r.Units
		vs[i] = Value{Tag: TagResolution, Raw: b}
	}
	return Attribute{Name: name, Values: vs}
}

func RangeAttr(name string, lower, upper int32) Attribute {
	b := make([]byte, 8)
	binary.BigEndian.PutUint32(b[0:4], uint32(lower))
	binary.BigEndian.PutUint32(b[4:8], uint32(upper))
	return Attribute{Name: name, Values: []Value{{Tag: TagRangeOfInteger, Raw: b}}}
}

func CollectionAttrVal(name string, cols ...[]Attribute) Attribute {
	vs := make([]Value, len(cols))
	for i, c := range cols {
		vs[i] = Value{Tag: TagBegCollection, Collection: c}
	}
	return Attribute{Name: name, Values: vs}
}
