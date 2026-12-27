package pluginstore

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Version is the plugin protocol version this host speaks.
const Version = 1

const (
	maxHeader = 1 << 20 // JSON header bytes, in either direction
	maxBody   = 1 << 30 // raw body bytes, in either direction
)

// response is the header of every frame a plugin sends.
type response struct {
	OK       *bool   `json:"ok"`
	Code     string  `json:"code"`
	Error    string  `json:"error"`
	Size     *int64  `json:"size"` // body length; presence means a body follows
	Protocol int     `json:"protocol"`
	Name     string  `json:"name"`
	Total    *int64  `json:"total"` // get: size of the whole object
	Info     *entry  `json:"info"`
	Entries  []entry `json:"entries"`
	Done     bool    `json:"done"`
}

type entry struct {
	Key   string  `json:"key"`
	Size  *int64  `json:"size"`
	MTime float64 `json:"mtime"` // Unix seconds, 0 if unknown
}

func writeFrame(w io.Writer, header []byte, body []byte) error {
	if len(header) > maxHeader {
		return fmt.Errorf("request header of %d bytes exceeds the %d byte limit", len(header), maxHeader)
	}
	buf := binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(header)), uint32(len(header)))
	if _, err := w.Write(append(buf, header...)); err != nil {
		return fmt.Errorf("writing to plugin: %w", err)
	}
	if len(body) > 0 {
		if _, err := w.Write(body); err != nil {
			return fmt.Errorf("writing to plugin: %w", err)
		}
	}
	return nil
}

// readHeader reads a frame's header. The caller must then consume the body.
func readHeader(r io.Reader) (*response, error) {
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return nil, fmt.Errorf("reading from plugin: %w", eofErr(err))
	}
	l := binary.BigEndian.Uint32(n[:])
	if l == 0 || l > maxHeader {
		return nil, fmt.Errorf("protocol violation: header length %d (is the plugin printing to stdout?)", l)
	}
	h := make([]byte, l)
	if _, err := io.ReadFull(r, h); err != nil {
		return nil, fmt.Errorf("reading header from plugin: %w", eofErr(err))
	}
	var resp response
	if err := json.Unmarshal(h, &resp); err != nil {
		return nil, fmt.Errorf("protocol violation: bad JSON header: %w", err)
	}
	if resp.OK == nil {
		return nil, errors.New(`protocol violation: header has no "ok" field`)
	}
	if resp.Size != nil && (*resp.Size < 0 || *resp.Size > maxBody) {
		return nil, fmt.Errorf("protocol violation: body size %d", *resp.Size)
	}
	return &resp, nil
}

func readBody(r io.Reader, n int64) ([]byte, error) {
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, fmt.Errorf("short body from plugin (wanted %d bytes): %w", n, eofErr(err))
	}
	return b, nil
}

func eofErr(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}
