package seenzus

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
)

const unbindCapability = "binding_unbind_v1"

var (
	generationID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")
	bearerValue  = regexp.MustCompile("^[A-Za-z0-9_-]{43}$")
)

// A custom label is not an origin. Always use the exact HTTPS base saved
// with the deferred exchange, never a broker, wake payload or response URL.
func bindingEndpoint(base string) bool {
	u, err := url.Parse(base)
	return err == nil && httpsOrigin(base) != "" && !u.ForceQuery && u.RawQuery == "" && u.RawPath == "" &&
		(u.Path == "" || path.Clean(u.Path) == u.Path && u.Path != "/") && !strings.Contains(u.Path, "%")
}

type cloudBinding struct {
	API, ID, Proof string
	// Request is our durable idempotency key. Operation is the server's
	// canonical operation after coalescing with other requests on this generation.
	Request, Operation string `json:",omitempty"`
	Denied             bool   `json:",omitempty"`
	// Terminal without an outstanding receipt (already cleared or expired).
	NoAck bool `json:",omitempty"`
}

func sameCloud(a, b *cloudBinding) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func (g cloudBinding) valid(b Binding) bool {
	return bindingEndpoint(g.API) && matchesEnvironment(g.API, b.Environment) &&
		b.Source == "web_pair" && b.Broker != "" && generationID.MatchString(g.ID) && bearerValue.MatchString(g.Proof) &&
		(g.Request == "" || generationID.MatchString(g.Request)) &&
		(g.Operation == "" || generationID.MatchString(g.Operation)) &&
		(!g.NoAck || b.Retiring && g.Operation != "" && !b.RetireLocalOnly) &&
		(b.Pending == nil || b.Pending.API == g.API && g.Request == "" && g.Operation == "")
}

type bindingAnswer struct {
	code    int
	body    object
	offline bool
	retry   time.Duration
}

// The pairing helper loses 202 bodies. Keep only bounded, unambiguous JSON
// here and never propagate a transport error, response text or secret to a UI.
func bindingPost(ctx context.Context, api, action, proof string, body object) bindingAnswer {
	if !bindingEndpoint(api) || !bearerValue.MatchString(proof) {
		return bindingAnswer{}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return bindingAnswer{}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api+"/integrations/ha/web-pairing/callback/"+action, bytes.NewReader(raw))
	if err != nil {
		return bindingAnswer{}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+proof)
	req.Header.Set("Cache-Control", "no-store")
	client := http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		var op *net.OpError
		var dns *net.DNSError
		return bindingAnswer{offline: ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.As(err, &dns) || errors.As(err, &op) && op.Op == "dial")}
	}
	defer res.Body.Close()
	out := bindingAnswer{code: res.StatusCode}
	data, err := io.ReadAll(io.LimitReader(res.Body, 16385))
	if err != nil || len(data) > 16384 || !jsontext.Value(data).IsValid() || json.Unmarshal(data, &out.body) != nil {
		out.body = nil
		return out
	}
	if n, ok := out.body["retryAfterSeconds"].(float64); ok && n >= 1 && n <= 86400 && n == float64(int(n)) {
		out.retry = time.Duration(n) * time.Second
	}
	return out
}

func (g cloudBinding) status(ctx context.Context) bindingAnswer {
	body := object{"bindingId": g.ID}
	if op := first(g.Operation, g.Request); op != "" {
		body["operationId"] = op
	}
	return bindingPost(ctx, g.API, "binding-status", g.Proof, body)
}

func (g cloudBinding) unbind(ctx context.Context) bindingAnswer {
	return bindingPost(ctx, g.API, "unbind", g.Proof, object{"bindingId": g.ID, "operationId": g.Request, "confirm": true})
}

func (r bindingAnswer) matches(id string) bool {
	return r.body["ok"] == true && r.body["bindingId"] == id && r.body["error"] == nil
}

func (r bindingAnswer) active(g cloudBinding) bool {
	return r.code == 200 && r.matches(g.ID) && r.body["state"] == "active" &&
		r.body["sourceDetached"] != true && r.body["credentialsRevoked"] != true
}

func (r bindingAnswer) operation(g cloudBinding) string {
	op := str(r.body["operationId"])
	if !r.matches(g.ID) || !generationID.MatchString(op) || op == g.ID || g.Operation != "" && op != g.Operation {
		return ""
	}
	if v, ok := r.body["requestOperationId"]; ok && v != first(g.Operation, g.Request) {
		return ""
	}
	return op
}

func (r bindingAnswer) terminal(g cloudBinding) (unbindReceipt, bool) {
	op := r.operation(g)
	if r.code != 200 || op == "" || r.body["state"] != "unbound" && r.body["state"] != "superseded" ||
		r.body["sourceDetached"] != true || r.body["credentialsRevoked"] != true {
		return unbindReceipt{}, false
	}
	// The terminal result outlives the ACK window. Only a fully absent
	// pair or a valid expired pair may skip the acknowledgement.
	ack := unbindReceipt{API: g.API, ID: g.ID, Operation: op}
	proof, hasProof := r.body["ackProof"]
	until, hasExpiry := r.body["ackExpiresAt"]
	if !hasProof && !hasExpiry {
		return ack, true
	}
	expiry, err := time.Parse(time.RFC3339Nano, str(until))
	if err != nil || expiry.IsZero() || !bearerValue.MatchString(str(proof)) || proof == g.Proof {
		return unbindReceipt{}, false
	}
	if expiry.After(time.Now()) {
		ack.Proof, ack.Expires = str(proof), expiry
	}
	return ack, true
}
