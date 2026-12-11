package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ModelPath builds the path of operation on model as the AWS runtime JSON formats address a model, percent-encoding reserved bytes except
// colons.
func ModelPath(model, operation string) string {
	var b strings.Builder
	for i := 0; i < len(model); i++ {
		c := model[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~', c == ':':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return "/model/" + b.String() + "/" + operation
}

// ErrorOf extracts the AWS error code and message from response headers, JSON body, or HTTP status.
func ErrorOf(header http.Header, status int, body []byte) (string, string) {
	var payload map[string]any
	_ = json.Unmarshal(body, &payload)
	message, _ := payload["message"].(string)
	if message == "" {
		message, _ = payload["Message"].(string)
	}
	code := header.Get("x-amzn-ErrorType")
	for _, key := range []string{"__type", "code", "Code"} {
		if code != "" {
			break
		}
		code, _ = payload[key].(string)
	}
	if code == "" {
		code = strconv.Itoa(status)
	}
	code, _, _ = strings.Cut(code, ":")
	if i := strings.LastIndexByte(code, '#'); i >= 0 {
		code = code[i+1:]
	}
	return strings.TrimSpace(code), message
}

// Call executes an AWS JSON API request using sign or a bearer token, decoding the response into out.
func Call(ctx context.Context, client *http.Client, operation, method, address string, in any, sign func(*http.Request, []byte) error, bearer string,
	out any) error {
	var body []byte
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = data
	}
	request, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if in != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Accept", "application/json")
	switch {
	case sign != nil:
		if err := sign(request, body); err != nil {
			return err
		}
	case bearer != "":
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 16<<20))
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		code, message := ErrorOf(response.Header, response.StatusCode, data)
		return &ServiceError{Operation: operation, StatusCode: response.StatusCode, Code: code, Message: message}
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

// Signer returns a SigV4 request signer for service. It signs for the region named finds in the request host, or for region when named is
// nil or finds none.
func Signer(keys Provider, service, region string, named func(host string) string) func(request *http.Request, body []byte) error {
	return func(request *http.Request, body []byte) error {
		current, err := keys.Retrieve(request.Context())
		if err != nil {
			return err
		}
		signing := region
		if named != nil {
			if found := named(request.URL.Host); found != "" {
				signing = found
			}
		}
		return Sign(request, body, current, service, signing, time.Now())
	}
}
