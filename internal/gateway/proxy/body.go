package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/textproto"
	"strings"
)

var (
	errBudget   = errors.New("the budget for request bodies is used up")
	errTooLarge = errors.New("the request body is too large")

	errNoModel        = errors.New("the request names no model")
	errSeveralModels  = errors.New("the request names the model more than once")
	errMalformedParts = errors.New("the multipart body is malformed")
)

const (
	// firstRead is the buffer a body starts with.
	firstRead = 4 << 10
	// maxModelName limits the length of the field model.
	maxModelName = 1024
	// maxParts and maxPartHeader limit multipart bodies.
	maxParts      = 1000
	maxPartHeader = 64 << 10
)

// readBody reads the body of a request of at most limit bytes. It takes room
// in the budget as the buffer grows, so that a client holds only what it
// sent. The caller releases the reserved bytes, also after an error.
func (p *Proxy) readBody(r *http.Request, limit int64) (body []byte, reserved int64, err error) {
	most := limit
	if r.ContentLength >= 0 {
		most = min(limit, r.ContentLength)
	}
	for size := min(int64(firstRead), most); ; size = min(2*size, most) {
		if !p.reserve(size - reserved) {
			return nil, reserved, errBudget
		}
		reserved = size
		grown := make([]byte, size)
		n := copy(grown, body)
		m, err := io.ReadFull(r.Body, grown[n:])
		body = grown[:n+m]
		switch {
		case err == io.EOF || err == io.ErrUnexpectedEOF:
			// net/http reports a body shorter than its Content-Length with
			// ErrUnexpectedEOF too.
			if r.ContentLength >= 0 && int64(len(body)) < r.ContentLength {
				return nil, reserved, io.ErrUnexpectedEOF
			}
			return body, reserved, nil
		case err != nil:
			return nil, reserved, err
		case size == most:
			// The buffer is full: the body ends here or is too large.
			var one [1]byte
			if n, err := io.ReadFull(r.Body, one[:]); n > 0 {
				return nil, reserved, errTooLarge
			} else if err != io.EOF {
				return nil, reserved, err
			}
			return body, reserved, nil
		}
	}
}

// modelField is the field model of a request and where its value is in the
// body: body[start:end], with the quotes of a JSON string.
type modelField struct {
	name       string
	start, end int
	json       bool
}

// encode is the value with another name, to put in place of the old one.
func (f modelField) encode(name string) []byte {
	if !f.json {
		return []byte(name)
	}
	b, _ := json.Marshal(name)
	return b
}

// findModel finds the field model of a JSON or multipart request. A request
// that names the model twice is refused: servers disagree on which one
// counts.
func findModel(contentType string, body []byte) (modelField, error) {
	mt, params, _ := mime.ParseMediaType(contentType)
	var f modelField
	var err error
	if strings.HasPrefix(mt, "multipart/") {
		f, err = findModelPart(body, params["boundary"])
	} else {
		f, err = findModelJSON(body)
	}
	if err == nil && f.name == "" {
		err = errNoModel
	}
	return f, err
}

// findModelJSON finds the field without decoding the body, which can be
// tens of megabytes of images.
func findModelJSON(body []byte) (f modelField, err error) {
	if !json.Valid(body) {
		return f, errNoModel
	}
	// From here on the body is one valid JSON value.
	i := skipSpace(body, 0)
	if body[i] != '{' {
		return f, errNoModel
	}
	found := false
	for i++; ; i++ { // after { or ,
		i = skipSpace(body, i)
		if body[i] == '}' {
			break
		}
		key := i
		i = skipString(body, i)
		isModel := isModelKey(body[key:i])
		i = skipSpace(body, i) + 1 // the colon
		i = skipSpace(body, i)
		start := i
		i = skipValue(body, i)
		if isModel {
			if found {
				return f, errSeveralModels
			}
			found = true
			f = modelField{start: start, end: i, json: true}
			// Escapes take up to six bytes per character.
			if body[start] != '"' || i-start > 6*maxModelName || json.Unmarshal(body[start:i], &f.name) != nil {
				return f, errNoModel
			}
		}
		i = skipSpace(body, i)
		if body[i] == '}' {
			break
		}
	}
	return f, nil
}

// isModelKey reports whether a JSON string, with its quotes, is "model",
// also if it is written with escapes.
func isModelKey(quoted []byte) bool {
	if len(quoted) > len(`"`)*2+6*len("model") {
		return false
	}
	var s string
	return json.Unmarshal(quoted, &s) == nil && s == "model"
}

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// skipString returns the index after the string that starts at i.
func skipString(b []byte, i int) int {
	for i++; b[i] != '"'; i++ {
		if b[i] == '\\' {
			i++
		}
	}
	return i + 1
}

// skipValue returns the index after the value that starts at i.
func skipValue(b []byte, i int) int {
	switch b[i] {
	case '"':
		return skipString(b, i)
	case '{', '[':
		depth := 0
		for {
			switch b[i] {
			case '"':
				i = skipString(b, i)
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
			i++
			if depth == 0 {
				return i
			}
		}
	default: // a number, true, false or null
		for b[i] != ',' && b[i] != '}' && b[i] != ']' && skipSpace(b, i) == i {
			i++
		}
		return i
	}
}

// findModelPart finds the part of the form field model.
func findModelPart(body []byte, boundary string) (f modelField, err error) {
	if boundary == "" {
		return f, errMalformedParts
	}
	dash := []byte("--" + boundary)
	sep := append([]byte("\r\n"), dash...)
	i := 0
	if !bytes.HasPrefix(body, dash) { // skip a preamble
		at := bytes.Index(body, sep)
		if at < 0 {
			return f, errMalformedParts
		}
		i = at + 2
	}
	found := false
	for range maxParts {
		i += len(dash)
		if bytes.HasPrefix(body[i:], []byte("--")) {
			return f, nil
		}
		nl := bytes.Index(body[i:], []byte("\r\n"))
		if nl < 0 || len(bytes.Trim(body[i:i+nl], " \t")) > 0 {
			return f, errMalformedParts
		}
		i += nl
		head := bytes.Index(body[i:], []byte("\r\n\r\n"))
		if head < 0 || head > maxPartHeader {
			return f, errMalformedParts
		}
		header := body[i+2 : max(i+2, i+head+4)]
		start := i + head + 4
		size := bytes.Index(body[start:], sep)
		if size < 0 {
			return f, errMalformedParts
		}
		h, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(header))).ReadMIMEHeader()
		if err != nil {
			return f, errMalformedParts
		}
		if _, params, err := mime.ParseMediaType(h.Get("Content-Disposition")); err == nil && params["name"] == "model" {
			if found {
				return f, errSeveralModels
			}
			found = true
			if size > maxModelName {
				return f, errNoModel
			}
			f = modelField{name: strings.TrimSpace(string(body[start : start+size])), start: start, end: start + size}
		}
		i = start + size + 2
	}
	return f, errMalformedParts
}
