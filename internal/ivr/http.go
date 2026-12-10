package ivr

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/shridarpatil/tring/internal/safehttp"
)

// httpRespBodyCap bounds how much of a callback response we read.
const httpRespBodyCap = 1 << 20 // 1 MiB

// defaultHTTPClient is used when a caller passes no client: SSRF-guarded with
// no allowlist (the per-node timeout comes from the caller's ctx).
var defaultHTTPClient = safehttp.NewClient(nil, 0)

// HTTPResult is what an http_callback request came to. Status is the response
// code (0 when no response arrived) and Err says why a request never got one;
// both are for traces and logs, the walk only follows Outcome.
type HTTPResult struct {
	Outcome string            // "http:2xx" or "http:non2xx"
	Stash   map[string]string // top-level fields of a 2xx JSON object body
	Status  int
	Err     string
}

// RunHTTPCallback performs an http_callback node's request — templating {{vars}}
// into the URL + body — and returns the branch outcome plus, on a 2xx with a
// JSON object body, the top-level fields stringified (for the caller to stash
// into flow vars / CDR channel vars). It never errors the call: a bad URL or a
// failed/non-2xx request returns "http:non2xx". This is the transport-agnostic
// core shared by the FreeSWITCH executor and the pion IVR driver. The URL is
// tenant-controlled, so client must be a safehttp client (nil → one with no
// private-range allowlist).
func RunHTTPCallback(ctx context.Context, n *Node, vars map[string]string, client *http.Client) (outcome string, stash map[string]string, err error) {
	res := DoHTTPCallback(ctx, n, vars, client)
	return res.Outcome, res.Stash, nil
}

// DoHTTPCallback is RunHTTPCallback that also reports the response status or
// the reason there was none, for the flow simulator's trace.
func DoHTTPCallback(ctx context.Context, n *Node, vars map[string]string, client *http.Client) HTTPResult {
	failed := func(status int, why string) HTTPResult {
		return HTTPResult{Outcome: "http:non2xx", Status: status, Err: why}
	}
	if client == nil {
		client = defaultHTTPClient
	}
	url := SubstituteVars(StringFromConfig(n.Config, "url"), vars)
	if url == "" {
		return failed(0, "no URL")
	}
	method := strings.ToUpper(StringFromConfig(n.Config, "method"))
	if method == "" {
		method = "GET"
	}

	var body io.Reader
	bodyTmpl := StringFromConfig(n.Config, "body_template")
	if bodyTmpl != "" {
		body = strings.NewReader(SubstituteVars(bodyTmpl, vars))
	}
	req, reqErr := http.NewRequestWithContext(ctx, method, url, body)
	if reqErr != nil {
		return failed(0, reqErr.Error())
	}
	if bodyTmpl != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range MapStringFromConfig(n.Config, "headers") {
		req.Header.Set(k, v)
	}

	resp, doErr := client.Do(req)
	if doErr != nil {
		return failed(0, doErr.Error())
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, httpRespBodyCap))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return failed(resp.StatusCode, "")
	}

	res := HTTPResult{Outcome: "http:2xx", Status: resp.StatusCode}
	var obj map[string]any
	if json.Unmarshal(respBody, &obj) == nil {
		res.Stash = make(map[string]string, len(obj))
		for k, v := range obj {
			res.Stash[k] = StringifyJSON(v)
		}
	}
	return res
}
