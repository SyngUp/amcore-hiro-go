// Package plist implements an Apple XML property list (plist 1.0) encoder and
// decoder using only the Go standard library.
package plist

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	xmlHeader   = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n"
	plistHeader = "<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n"
)

// MarshalXML encodes v into an Apple XML plist 1.0 document.
// Supported Go types:
//   - map[string]any (keys emitted in sorted order)
//   - []any, []string, []map[string]any
//   - string
//   - bool
//   - int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64
//   - float32, float64
//   - []byte (encoded as <data>)
//   - time.Time (encoded as <date> in UTC RFC3339)
func MarshalXML(v any) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(xmlHeader)
	buf.WriteString(plistHeader)
	buf.WriteString("<plist version=\"1.0\">\n")
	if err := encodeValue(&buf, v, 0); err != nil {
		return nil, err
	}
	buf.WriteString("</plist>\n")
	return buf.Bytes(), nil
}

func writeIndent(buf *bytes.Buffer, depth int) {
	for i := 0; i < depth; i++ {
		buf.WriteByte('\t')
	}
}

func escapeXML(buf *bytes.Buffer, s string) {
	_ = xml.EscapeText(buf, []byte(s))
}

func encodeValue(buf *bytes.Buffer, v any, depth int) error {
	switch x := v.(type) {
	case map[string]any:
		writeIndent(buf, depth)
		if len(x) == 0 {
			buf.WriteString("<dict/>\n")
			return nil
		}
		buf.WriteString("<dict>\n")
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			writeIndent(buf, depth+1)
			buf.WriteString("<key>")
			escapeXML(buf, k)
			buf.WriteString("</key>\n")
			if err := encodeValue(buf, x[k], depth+1); err != nil {
				return fmt.Errorf("plist key %q: %w", k, err)
			}
		}
		writeIndent(buf, depth)
		buf.WriteString("</dict>\n")
		return nil
	case map[string]string:
		m := make(map[string]any, len(x))
		for k, val := range x {
			m[k] = val
		}
		return encodeValue(buf, m, depth)
	case []any:
		writeIndent(buf, depth)
		if len(x) == 0 {
			buf.WriteString("<array/>\n")
			return nil
		}
		buf.WriteString("<array>\n")
		for i, elem := range x {
			if err := encodeValue(buf, elem, depth+1); err != nil {
				return fmt.Errorf("plist array[%d]: %w", i, err)
			}
		}
		writeIndent(buf, depth)
		buf.WriteString("</array>\n")
		return nil
	case []string:
		arr := make([]any, len(x))
		for i, s := range x {
			arr[i] = s
		}
		return encodeValue(buf, arr, depth)
	case string:
		writeIndent(buf, depth)
		buf.WriteString("<string>")
		escapeXML(buf, x)
		buf.WriteString("</string>\n")
		return nil
	case bool:
		writeIndent(buf, depth)
		if x {
			buf.WriteString("<true/>\n")
		} else {
			buf.WriteString("<false/>\n")
		}
		return nil
	case int:
		writeIndent(buf, depth)
		fmt.Fprintf(buf, "<integer>%d</integer>\n", x)
		return nil
	case int8:
		writeIndent(buf, depth)
		fmt.Fprintf(buf, "<integer>%d</integer>\n", x)
		return nil
	case int16:
		writeIndent(buf, depth)
		fmt.Fprintf(buf, "<integer>%d</integer>\n", x)
		return nil
	case int32:
		writeIndent(buf, depth)
		fmt.Fprintf(buf, "<integer>%d</integer>\n", x)
		return nil
	case int64:
		writeIndent(buf, depth)
		fmt.Fprintf(buf, "<integer>%d</integer>\n", x)
		return nil
	case uint:
		writeIndent(buf, depth)
		fmt.Fprintf(buf, "<integer>%d</integer>\n", x)
		return nil
	case uint8:
		writeIndent(buf, depth)
		fmt.Fprintf(buf, "<integer>%d</integer>\n", x)
		return nil
	case uint16:
		writeIndent(buf, depth)
		fmt.Fprintf(buf, "<integer>%d</integer>\n", x)
		return nil
	case uint32:
		writeIndent(buf, depth)
		fmt.Fprintf(buf, "<integer>%d</integer>\n", x)
		return nil
	case uint64:
		writeIndent(buf, depth)
		fmt.Fprintf(buf, "<integer>%d</integer>\n", x)
		return nil
	case float32:
		writeIndent(buf, depth)
		buf.WriteString("<real>")
		buf.WriteString(strconv.FormatFloat(float64(x), 'g', -1, 32))
		buf.WriteString("</real>\n")
		return nil
	case float64:
		writeIndent(buf, depth)
		buf.WriteString("<real>")
		buf.WriteString(strconv.FormatFloat(x, 'g', -1, 64))
		buf.WriteString("</real>\n")
		return nil
	case []byte:
		writeIndent(buf, depth)
		buf.WriteString("<data>\n")
		enc := base64.StdEncoding.EncodeToString(x)
		const lineWidth = 76
		for i := 0; i < len(enc); i += lineWidth {
			end := min(i+lineWidth, len(enc))
			writeIndent(buf, depth)
			buf.WriteString(enc[i:end])
			buf.WriteByte('\n')
		}
		writeIndent(buf, depth)
		buf.WriteString("</data>\n")
		return nil
	case time.Time:
		writeIndent(buf, depth)
		buf.WriteString("<date>")
		buf.WriteString(x.UTC().Format("2006-01-02T15:04:05Z"))
		buf.WriteString("</date>\n")
		return nil
	default:
		return fmt.Errorf("plist: unsupported type %T", v)
	}
}

// UnmarshalXML decodes an Apple XML plist 1.0 document into Go values:
//   - <dict>    -> map[string]any
//   - <array>   -> []any
//   - <string>  -> string
//   - <integer> -> int64 (or uint64 if > math.MaxInt64)
//   - <real>    -> float64
//   - <true/>   -> true
//   - <false/>  -> false
//   - <data>    -> []byte
//   - <date>    -> time.Time
func UnmarshalXML(data []byte) (any, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, errors.New("plist: empty document")
			}
			return nil, fmt.Errorf("plist: %w", err)
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if start.Name.Local == "plist" {
			return decodeFirstChild(dec, "plist")
		}
		return decodeElement(dec, start)
	}
}

// UnmarshalXMLDict decodes an XML plist document and asserts the root is a <dict>.
func UnmarshalXMLDict(data []byte) (map[string]any, error) {
	v, err := UnmarshalXML(data)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("plist: expected root dict, got %T", v)
	}
	return m, nil
}

func decodeFirstChild(dec *xml.Decoder, parent string) (any, error) {
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("plist: unexpected EOF inside <%s>: %w", parent, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			return decodeElement(dec, t)
		case xml.EndElement:
			if t.Name.Local == parent {
				return nil, fmt.Errorf("plist: empty <%s>", parent)
			}
		}
	}
}

func decodeElement(dec *xml.Decoder, start xml.StartElement) (any, error) {
	switch start.Name.Local {
	case "dict":
		return decodeDict(dec)
	case "array":
		return decodeArray(dec)
	case "string":
		return decodeText(dec, "string")
	case "integer":
		text, err := decodeText(dec, "integer")
		if err != nil {
			return nil, err
		}
		s := strings.TrimSpace(text)
		if v, err := strconv.ParseInt(s, 0, 64); err == nil {
			return v, nil
		}
		if u, err := strconv.ParseUint(s, 0, 64); err == nil {
			return u, nil
		}
		return nil, fmt.Errorf("plist: invalid integer %q", s)
	case "real":
		text, err := decodeText(dec, "real")
		if err != nil {
			return nil, err
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if err != nil {
			return nil, fmt.Errorf("plist: invalid real %q: %w", text, err)
		}
		return f, nil
	case "true":
		if err := skipToEnd(dec, "true"); err != nil {
			return nil, err
		}
		return true, nil
	case "false":
		if err := skipToEnd(dec, "false"); err != nil {
			return nil, err
		}
		return false, nil
	case "data":
		text, err := decodeText(dec, "data")
		if err != nil {
			return nil, err
		}
		compact := strings.Map(func(r rune) rune {
			switch r {
			case ' ', '\t', '\r', '\n':
				return -1
			default:
				return r
			}
		}, text)
		if compact == "" {
			return []byte{}, nil
		}
		raw, err := base64.StdEncoding.DecodeString(compact)
		if err != nil {
			raw, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(compact, "="))
			if err != nil {
				return nil, fmt.Errorf("plist: invalid base64 data: %w", err)
			}
		}
		return raw, nil
	case "date":
		text, err := decodeText(dec, "date")
		if err != nil {
			return nil, err
		}
		s := strings.TrimSpace(text)
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05Z"} {
			if ts, err := time.Parse(layout, s); err == nil {
				return ts.UTC(), nil
			}
		}
		return nil, fmt.Errorf("plist: invalid date %q", s)
	default:
		return nil, fmt.Errorf("plist: unknown element <%s>", start.Name.Local)
	}
}

func decodeDict(dec *xml.Decoder) (map[string]any, error) {
	out := make(map[string]any)
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("plist: unexpected EOF in <dict>: %w", err)
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name.Local == "dict" {
				return out, nil
			}
		case xml.StartElement:
			if t.Name.Local != "key" {
				return nil, fmt.Errorf("plist: expected <key> in <dict>, got <%s>", t.Name.Local)
			}
			key, err := decodeText(dec, "key")
			if err != nil {
				return nil, err
			}
			val, err := decodeNextValue(dec)
			if err != nil {
				return nil, fmt.Errorf("plist: value for key %q: %w", key, err)
			}
			out[key] = val
		}
	}
}

func decodeArray(dec *xml.Decoder) ([]any, error) {
	out := []any{}
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("plist: unexpected EOF in <array>: %w", err)
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name.Local == "array" {
				return out, nil
			}
		case xml.StartElement:
			val, err := decodeElement(dec, t)
			if err != nil {
				return nil, err
			}
			out = append(out, val)
		}
	}
}

func decodeNextValue(dec *xml.Decoder) (any, error) {
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			return decodeElement(dec, t)
		case xml.EndElement:
			return nil, fmt.Errorf("unexpected </%s> where value was expected", t.Name.Local)
		}
	}
}

func decodeText(dec *xml.Decoder, tag string) (string, error) {
	var sb strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", fmt.Errorf("plist: unexpected EOF in <%s>: %w", tag, err)
		}
		switch t := tok.(type) {
		case xml.CharData:
			sb.Write(t)
		case xml.EndElement:
			if t.Name.Local == tag {
				return sb.String(), nil
			}
		}
	}
}

func skipToEnd(dec *xml.Decoder, tag string) error {
	for {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if end, ok := tok.(xml.EndElement); ok && end.Name.Local == tag {
			return nil
		}
	}
}
