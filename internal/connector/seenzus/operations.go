package seenzus

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	bolt "go.etcd.io/bbolt"
)

const operationsFile = "connector-operations.json" // legacy portable format
const operationDB = "connector-operations.db"
const mergeBatch = 128

var keysBucket = []byte("operation-keys")

type record struct {
	Fingerprint string
	Completed   *outcome
	At          time.Time
}

type stores struct{ live, portable *bolt.DB }

func openStore(dir string) (*bolt.DB, error) {
	if err := config.RestrictDir(dir); err != nil {
		return nil, err
	}
	file := filepath.Join(dir, operationDB)
	if info, err := os.Lstat(file); err == nil && !info.Mode().IsRegular() {
		return nil, unavailable()
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return bolt.Open(file, 0600, &bolt.Options{Timeout: 2 * time.Second})
}

// Lock in the same order for every operation, then close both handles. Windows
// backups can swap directories as soon as the connector has stopped.
func withStores(root string, fn func(stores) error) error {
	runtime := filepath.Join(root, "connector-runtime")
	if err := config.RestrictDir(runtime); err != nil {
		return err
	}
	liveDir := filepath.Join(runtime, "private")
	baseDir := filepath.Join(root, "private")
	live, err := openStore(liveDir)
	if err != nil {
		return err
	}
	defer live.Close()
	base, err := openStore(baseDir)
	if err != nil {
		return err
	}
	defer base.Close()
	if err = importLegacy(live, liveDir); err != nil {
		return err
	}
	if err = importLegacy(base, baseDir); err != nil {
		return err
	}
	return fn(stores{live, base})
}

// A conflicting fingerprint can never be dispatched again. Otherwise the live
// record wins, including in-flight controls whose outcome is unknown.
func mergeRecord(live, portable []byte) ([]byte, error) {
	if len(live) == 0 {
		return portable, nil
	}
	if len(portable) == 0 || bytes.Equal(live, portable) {
		return live, nil
	}
	var l, p record
	if json.Unmarshal(live, &l) != nil || json.Unmarshal(portable, &p) != nil {
		return nil, unavailable()
	}
	if l.Fingerprint == p.Fingerprint {
		return live, nil
	}
	return json.Marshal(record{Fingerprint: "conflict"})
}

func importLegacy(db *bolt.DB, dir string) error {
	path := filepath.Join(dir, operationsFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return unavailable()
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return unavailable()
	}
	// Commit bounded batches; a crash before removing the source reimports them idempotently.
	for dec.More() {
		err = db.Update(func(tx *bolt.Tx) error {
			b, err := tx.CreateBucketIfNotExists(keysBucket)
			if err != nil {
				return err
			}
			for i := 0; i < mergeBatch && dec.More(); i++ {
				tok, err := dec.Token()
				if err != nil {
					return err
				}
				key, ok := tok.(string)
				if !ok || len(key) != 64 {
					return unavailable()
				}
				k, err := hex.DecodeString(key)
				if err != nil {
					return unavailable()
				}
				var r record
				if err = dec.Decode(&r); err != nil {
					return err
				}
				raw, err := json.Marshal(r)
				if err != nil {
					return err
				}
				merged, err := mergeRecord(b.Get(k), raw)
				if err != nil {
					return err
				}
				if err = b.Put(k, merged); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if tok, err = dec.Token(); err != nil || tok != json.Delim('}') {
		return unavailable()
	}
	if _, err = dec.Token(); err != io.EOF {
		return unavailable()
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Remove(path)
}

// Copy the requested record before the read transaction ends (bbolt owns page buffers).
func readRecord(db *bolt.DB, key []byte) ([]byte, error) {
	var out []byte
	err := db.View(func(tx *bolt.Tx) error {
		if b := tx.Bucket(keysBucket); b != nil {
			out = bytes.Clone(b.Get(key))
		}
		return nil
	})
	return out, err
}
func putRecord(db *bolt.DB, key, raw []byte) error {
	return db.Update(func(tx *bolt.Tx) error {
		b, e := tx.CreateBucketIfNotExists(keysBucket)
		if e != nil {
			return e
		}
		return b.Put(key, raw)
	})
}
func (s stores) get(key []byte) (*record, error) {
	l, err := readRecord(s.live, key)
	if err != nil {
		return nil, err
	}
	p, err := readRecord(s.portable, key)
	if err != nil {
		return nil, err
	}
	raw, err := mergeRecord(l, p)
	if err != nil || raw == nil {
		return nil, err
	}
	var r record
	err = json.Unmarshal(raw, &r)
	return &r, err
}
func (s stores) put(key []byte, r record) error {
	raw, e := json.Marshal(r)
	if e != nil {
		return e
	}
	// The durable live fence must commit before the action. If the portable
	// commit fails, a retry observes the live fence and never redispatches.
	if e = putRecord(s.live, key, raw); e != nil {
		return e
	}
	return putRecord(s.portable, key, raw)
}

func (s stores) mergeKeys(keys [][]byte) error {
	// Two independent transactions, committed live-first with the same fail-closed
	// ordering as put. Bounded batches keep migration memory independent of history.
	l, e := s.live.Begin(true)
	if e != nil {
		return e
	}
	defer l.Rollback()
	p, e := s.portable.Begin(true)
	if e != nil {
		return e
	}
	defer p.Rollback()
	lb, e := l.CreateBucketIfNotExists(keysBucket)
	if e != nil {
		return e
	}
	pb, e := p.CreateBucketIfNotExists(keysBucket)
	if e != nil {
		return e
	}
	liveChanged, portableChanged := false, false
	for _, key := range keys {
		lv, pv := lb.Get(key), pb.Get(key)
		raw, e := mergeRecord(lv, pv)
		if e != nil {
			return e
		}
		if !bytes.Equal(lv, raw) {
			liveChanged = true
			if e = lb.Put(key, bytes.Clone(raw)); e != nil {
				return e
			}
		}
		if !bytes.Equal(pv, raw) {
			portableChanged = true
			if e = pb.Put(key, bytes.Clone(raw)); e != nil {
				return e
			}
		}
	}
	if liveChanged {
		if e = l.Commit(); e != nil {
			return e
		}
	}
	if portableChanged {
		return p.Commit()
	}
	return nil
}

func (s stores) scan(source *bolt.DB) error {
	var after []byte
	for {
		var batch [][]byte
		err := source.View(func(tx *bolt.Tx) error {
			b := tx.Bucket(keysBucket)
			if b == nil {
				return nil
			}
			c := b.Cursor()
			k, _ := c.First()
			if after != nil {
				k, _ = c.Seek(after)
				if bytes.Equal(k, after) {
					k, _ = c.Next()
				}
			}
			for k != nil && len(batch) < mergeBatch {
				batch = append(batch, bytes.Clone(k))
				k, _ = c.Next()
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		if err = s.mergeKeys(batch); err != nil {
			return err
		}
		after = batch[len(batch)-1]
	}
}

// SyncOperations is called with the connector stopped before snapshots or swaps
// and after installing a snapshot. A new host can fence only the imported baseline.
func SyncOperations(root string) error {
	for _, dir := range []string{filepath.Join(root, "private"), filepath.Join(root, "connector-runtime", "private")} {
		for _, name := range []string{operationDB, operationsFile} {
			_, err := os.Lstat(filepath.Join(dir, name))
			if err == nil {
				return withStores(root, func(s stores) error {
					// The current binding supplies optional legacy aliases. Its
					// absence or corruption must not prevent merging the journals
					// or replacing the binding with an authenticated snapshot.
					if b, err := New(root, nil).load(); err == nil {
						if err := s.remember(b); err != nil {
							return err
						}
					}
					if e := s.scan(s.live); e != nil {
						return e
					}
					return s.scan(s.portable)
				})
			}
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// Legacy operation rows only contain a hash. Preserve known historic broker
// spellings before retiring, replacing or restoring a binding. Namespaced keys
// sort separately from 32-byte operation digests and take part in the same
// portable/live union, so a restore cannot discard these aliases either.
func brokerPrefix(authority string) string { return "broker-alias/" + digest(authority) + "/" }
func (s stores) remember(b Binding) error {
	if b.Broker == "" {
		return nil
	}
	key := []byte(brokerPrefix(brokerIdentity(b.Broker)) + digest(b.Broker))
	return s.put(key, record{Fingerprint: b.Broker})
}
func rememberBroker(root string, b Binding) error {
	if b.Broker == "" {
		return nil
	}
	return withStores(root, func(s stores) error { return s.remember(b) })
}
func (s stores) brokerNames(b Binding) (map[string]bool, error) {
	authority := brokerIdentity(b.Broker)
	names := map[string]bool{authority: true}
	for _, name := range legacyBrokerNames(b.Broker) {
		names[name] = true
	}
	prefix := []byte(brokerPrefix(authority))
	for _, db := range []*bolt.DB{s.live, s.portable} {
		err := db.View(func(tx *bolt.Tx) error {
			bucket := tx.Bucket(keysBucket)
			if bucket == nil {
				return nil
			}
			cursor := bucket.Cursor()
			for k, v := cursor.Seek(prefix); bytes.HasPrefix(k, prefix); k, v = cursor.Next() {
				var rec record
				if json.Unmarshal(v, &rec) != nil {
					return unavailable()
				}
				old, e := binding(object{"broker": rec.Fingerprint, "bridge_id": "migration"})
				if e != nil || brokerIdentity(old.Broker) != authority {
					return unavailable()
				}
				for _, name := range legacyBrokerNames(old.Broker) {
					names[name] = true
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return names, nil
}

func (s stores) operation(b Binding, operation string) (*record, error) {
	names, err := s.brokerNames(b)
	if err != nil {
		return nil, err
	}
	var found *record
	for name := range names {
		d := digest([]string{name, b.TopicRoot, b.BridgeID, b.SourceID, operation})
		key, _ := hex.DecodeString(d)
		r, err := s.get(key)
		if err != nil {
			return nil, err
		}
		if r == nil {
			continue
		}
		if found == nil {
			found = r
			continue
		}
		if found.Fingerprint != r.Fingerprint {
			return &record{Fingerprint: "conflict"}, nil
		}
		if found.Completed == nil || r.Completed == nil || digest(found.Completed) != digest(r.Completed) {
			// Independent legacy spellings disagree on outcome. Keep the control
			// fenced and report uncertainty instead of claiming it was confirmed.
			found.Completed = nil
		}
	}
	return found, nil
}
func (c *Connector) claim(b Binding, req command) (string, *outcome) {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	operation := first(req.OperationKey, req.MsgID)
	id := digest([]string{brokerIdentity(b.Broker), b.TopicRoot, b.BridgeID, b.SourceID, operation})
	key, _ := hex.DecodeString(id)
	fp := digest([]any{req.Method, req.Path, req.Body})
	var replay *outcome
	err := withStores(c.root, func(s stores) error {
		row, e := s.operation(b, operation)
		if e != nil {
			return e
		}
		if row == nil {
			return s.put(key, record{Fingerprint: fp, At: time.Now().UTC()})
		}
		switch {
		case row.Fingerprint != fp:
			replay = &outcome{Status: 409, Error: "idempotency_conflict"}
		case row.Completed == nil:
			replay = &outcome{Status: 409, Error: "control_outcome_unknown"}
		default:
			replay = row.Completed
		}
		return nil
	})
	if err != nil {
		return "", &outcome{Status: 503, Error: "operation_store_unavailable"}
	}
	if replay != nil {
		return "", replay
	}
	return id, nil
}
func (c *Connector) complete(id string, result outcome) bool {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	key, err := hex.DecodeString(id)
	if err != nil || len(key) != 32 {
		return false
	}
	return withStores(c.root, func(s stores) error {
		row, e := s.get(key)
		if e != nil {
			return e
		}
		if row == nil || row.Fingerprint == "conflict" {
			return unavailable()
		}
		row.Completed = &result
		return s.put(key, *row)
	}) == nil
}
