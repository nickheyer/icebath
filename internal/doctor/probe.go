package doctor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os/exec"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most of an answer a probe reads
const probed = 1 << 20

// Status and body of a request a check makes on the proxy and the authorities of the profile's environment, a redirect answered as it is
// and not followed, the body read up to a megabyte. The check's deadline ends it
func Probe(ctx context.Context, cfg *config.Config, method, address string, header http.Header, body []byte) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, address, reader)
	if err != nil {
		return 0, nil, err
	}
	for name, values := range header {
		req.Header[name] = values
	}
	client := httpx.Client(cfg.Getenv, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, httpx.Unaddressed(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, probed))
	return resp.StatusCode, data, err
}

// Path of a program on PATH, empty when there is none
func Program(name string) string {
	path, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	return path
}

// An error as one line a person reads beside a finding: what went wrong, without the trace of where, a deadline said in words
func Said(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return "no answer in time"
	case errors.Is(err, context.Canceled):
		return "stopped"
	}
	return strings.TrimSuffix(strs.Line(httpx.Unaddressed(err).Error()), ".")
}
