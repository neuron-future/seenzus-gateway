package seenzus

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"net/http"
	"time"
)

const (
	maxCatalogBytes     = 4 << 20
	catalogTooLarge     = "catalog_frame_too_large"
	catalogRejectedSize = "catalog_http_413"
)

type catalogMember struct {
	DeviceID   string `json:"deviceId"`
	InstanceID string `json:"instanceId"`
}

type catalogFrame struct {
	Version   int             `json:"version"`
	BridgeID  string          `json:"bridgeId"`
	Epoch     string          `json:"epoch"`
	Seq       uint64          `json:"seq"`
	Operation string          `json:"operationId"`
	Kind      string          `json:"kind"`
	Members   []catalogMember `json:"members"`
	Removed   []catalogMember `json:"removed"`
}

// []byte is base64 in the private JSON record. json.RawMessage would allow
// indentation or HTML escaping to alter the payload on a later write.
type storedFrame struct {
	Raw    []byte
	Digest string
	Cancel bool
	Keys   []removalKey
}

func frameDigest(raw []byte) string {
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func (f catalogFrame) cancelBody(digest string) []byte {
	raw, _ := json.Marshal(object{"version": 1, "kind": "cancel", "bridgeId": f.BridgeID, "epoch": f.Epoch,
		"seq": f.Seq, "operationId": f.Operation, "frameSha256": digest})
	return raw
}

func statusBody(bridge string) []byte {
	raw, _ := json.Marshal(object{"version": 1, "kind": "status", "bridgeId": bridge})
	return raw
}

// Do not use the unbind client or its credentials. The saved pairing API
// has already been checked against the local HTTPS origin policy.
func catalogPost(ctx context.Context, r removalCredential, raw []byte) (int, object) {
	// Also fence requests recovered from older versions.
	if len(raw) > maxCatalogBytes {
		return http.StatusRequestEntityTooLarge, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.API+"/mote/catalog-removal/v1", bytes.NewReader(raw))
	if err != nil {
		return 0, nil
	}
	req.Header.Set("Authorization", "Bearer "+r.Proof)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cache-Control", "no-store")
	client := http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return 0, nil
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return res.StatusCode, nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 8193))
	var out object
	if err != nil || len(data) > 8192 || !jsontext.Value(data).IsValid() {
		return 200, nil
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if d.Decode(&out) != nil {
		return 200, nil
	}
	return 200, out
}

func wireNumber(v any) uint64 {
	n, ok := v.(json.Number)
	if !ok {
		return 0
	}
	i, err := n.Int64()
	if err != nil || i <= 0 || i > 1<<53-1 {
		return 0
	}
	return uint64(i)
}

func readCatalogStatus(o object, bridge string) (epoch string, next uint64, valid bool) {
	if wireNumber(o["version"]) != 1 || o["bridgeId"] != bridge {
		return "", 0, false
	}
	if o["enabled"] == false && len(o) == 3 {
		return "", 0, true
	}
	epoch, next = str(o["epoch"]), wireNumber(o["nextSeq"])
	return epoch, next, len(o) == 5 && o["enabled"] == true && segment.MatchString(epoch) && next > 0
}

func (f catalogFrame) receipt(o object, digest string) string {
	if len(o) != 7 || wireNumber(o["version"]) != 1 || o["bridgeId"] != f.BridgeID || o["epoch"] != f.Epoch ||
		wireNumber(o["seq"]) != f.Seq || o["operationId"] != f.Operation || o["frameSha256"] != digest {
		return ""
	}
	switch state := str(o["state"]); state {
	case "committed", "cancelled":
		return state
	}
	return ""
}
