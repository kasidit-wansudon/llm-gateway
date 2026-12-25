package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	maxResponse = 64 << 20
	maxEvent    = 8 << 20
)

var errIdle = errors.New("provider sent nothing for too long")

// endpoint is one HTTP API: where it is and how to log in.
type endpoint struct {
	base   string
	header http.Header
	client *http.Client
	idle   time.Duration // longest silence inside a stream
}

func newEndpoint(base string, header http.Header, idle time.Duration) endpoint {
	header.Set("Content-Type", "application/json")
	return endpoint{
		base: strings.TrimRight(base, "/"), header: header, idle: idle,
		client: &http.Client{
			// Following a redirect would hand the provider key to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// post returns the response only if its status is 200.
func (e endpoint) post(ctx context.Context, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = e.header.Clone()
	res, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusOK {
		return res, nil
	}
	defer res.Body.Close()
	text, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	return nil, &StatusError{res.StatusCode, errorMessage(text), res.Header.Get("Retry-After")}
}

// errorMessage reads {"error":{"message":"..."}}, which OpenAI and Anthropic share.
func errorMessage(body []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error.Message != "" {
		return e.Error.Message
	}
	return "no further information"
}

func (e endpoint) postJSON(ctx context.Context, path string, body []byte) ([]byte, error) {
	res, err := e.post(ctx, path, body)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxResponse || !json.Valid(b) {
		return nil, errors.New("provider answered with something that is not JSON or far too long")
	}
	return b, nil
}

// postStream calls each with the data of every server-sent event until each
// returns done, the stream ends, or nothing arrives for e.idle.
func (e endpoint) postStream(ctx context.Context, path string, body []byte, each func(data []byte) (done bool, err error)) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watchdog := time.AfterFunc(e.idle, func() { cancel(errIdle) })
	defer watchdog.Stop()
	explain := func(err error) error {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return err
	}

	res, err := e.post(ctx, path, body)
	if err != nil {
		return explain(err)
	}
	defer res.Body.Close()

	events := newEventReader(res.Body)
	for {
		data, err := events.next()
		if err == io.EOF {
			// Both protocols announce their end. Without it the answer is cut off.
			return explain(io.ErrUnexpectedEOF)
		}
		if err != nil {
			return explain(err)
		}
		watchdog.Stop() // a slow client is not the provider's silence
		done, err := each(data)
		if err != nil || done {
			return err
		}
		watchdog.Reset(e.idle)
	}
}

// eventReader reads the data of server-sent events. Event names are skipped:
// both protocols repeat them inside the data.
type eventReader struct{ r *bufio.Reader }

func newEventReader(r io.Reader) eventReader { return eventReader{bufio.NewReaderSize(r, 16<<10)} }

func (e eventReader) next() ([]byte, error) {
	var data []byte
	seen := false
	for {
		line, err := e.line()
		if err != nil {
			return nil, err // an event without its closing blank line is incomplete
		}
		if len(line) == 0 {
			if seen {
				return data, nil
			}
			continue
		}
		value, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		if seen {
			data = append(data, '\n')
		}
		data, seen = append(data, bytes.TrimPrefix(value, []byte(" "))...), true
		if len(data) > maxEvent {
			return nil, fmt.Errorf("provider sent an event of more than %d bytes", maxEvent)
		}
	}
}

func (e eventReader) line() ([]byte, error) {
	var line []byte
	for {
		part, err := e.r.ReadSlice('\n')
		line = append(line, part...)
		if len(line) > maxEvent {
			return nil, fmt.Errorf("provider sent a line of more than %d bytes", maxEvent)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return nil, err
		}
		return bytes.TrimRight(line, "\r\n"), nil
	}
}
