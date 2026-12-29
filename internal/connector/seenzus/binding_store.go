package seenzus

import (
	"context"
	"errors"
	"os"
	"slices"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Keep the existing private layout. The outbox is in the same atomic file
// but outside Binding so later commits and legacy retirements preserve it.
type bindingRecord struct {
	Binding
	Receipts   []unbindReceipt `json:"unbind_receipts,omitempty"`
	RemovalSeq uint64          `json:"removal_seq,omitempty"`
	Removals   []removalEvent  `json:"removals,omitempty"`
	Catalog    *catalogLedger  `json:"catalog_ledger,omitempty"`
}

type unbindReceipt struct {
	API, ID, Operation, Proof string
	Expires                   time.Time
}

func readRecordFile(root string) (bindingRecord, error) {
	var rec bindingRecord
	err := config.ReadPrivate(root, bindingFile, &rec)
	if errors.Is(err, os.ErrNotExist) {
		return bindingRecord{}, nil
	}
	if err != nil {
		return bindingRecord{}, unavailable()
	}
	return rec, nil
}

// Require a durable directory entry before acting on any recovered intent.
// A successful read alone cannot distinguish a durable rename from one
// whose directory sync failed. This also covers restarts after that error.
// Caller holds life across the read and barrier.
func (c *Connector) syncBindingRecord() error {
	if c.cloud.barrier != nil {
		return c.cloud.barrier(c.root)
	}
	return config.SyncPrivate(c.root)
}

// Caller holds life. Always read the latest outbox before replacing Binding.
func (c *Connector) writeBinding(b Binding) error {
	rec, err := readRecordFile(c.root)
	if err != nil {
		return err
	}
	rec.Binding = b
	return c.publishBinding(rec)
}

func (c *Connector) publishBinding(rec bindingRecord) error {
	if !rec.Catalog.current(rec.Binding) {
		rec.Catalog = nil
		c.catalogEpoch = ""
		if c.catalogCancel != nil {
			c.catalogCancel()
		}
	}
	// Retirement, revocation and generation replacement invalidate the old
	// intents in the same atomic write. Never recycle the sequence counter.
	rec.Removals = slices.DeleteFunc(rec.Removals, func(e removalEvent) bool {
		return !e.current(rec.Binding) || rec.Catalog == nil || e.Epoch != rec.Catalog.Epoch
	})
	err := config.WritePrivate(c.root, bindingFile, rec)
	if err == nil && c.cloud.barrier != nil {
		// Simulate the final directory sync failing after replacement.
		err = c.cloud.barrier(c.root)
	}
	c.cloud.resync = err != nil
	if err == nil {
		c.projectCatalog(rec)
	}
	return err
}

// Restore must never replay a previously requested deletion (including one
// explicitly abandoned with --force), resurrect a proof, or roll back ACKs.
// Preserve the current machine's binding whenever either side uses v1.
func PreserveCloudBinding(root, staging string) error {
	current, err := readRecordFile(root)
	if err != nil {
		return err
	}
	old, err := readRecordFile(staging)
	if err != nil {
		return err
	}
	if current.Cloud == nil && old.Cloud == nil && current.CatalogRemoval.Proof == "" && old.CatalogRemoval.Proof == "" && len(current.Receipts) == 0 && len(old.Receipts) == 0 {
		if old.RemovalSeq == 0 && current.RemovalSeq == 0 {
			return nil
		}
		// Legacy restore keeps the staged pairing, never its stale outbox.
		old.RemovalSeq = max(old.RemovalSeq, current.RemovalSeq)
		old.Removals = slices.DeleteFunc(current.Removals, func(e removalEvent) bool {
			return !e.current(old.Binding)
		})
		return config.WritePrivate(staging, bindingFile, old)
	}
	if err = config.WritePrivate(staging, bindingFile, current); err != nil {
		return err
	}
	if err = config.WritePrivate(staging, pairingFile, pairingSession{}); err != nil {
		return err
	}
	return (&Connector{root: staging}).synchronizeIndex(current.Binding)
}

func (a unbindReceipt) validFor(g *cloudBinding) bool {
	return g != nil && a.ID == g.ID && a.API == g.API && a.Operation != g.ID &&
		generationID.MatchString(a.Operation) && (g.Operation == "" || a.Operation == g.Operation) &&
		(a.Proof == "" && a.Expires.IsZero() || !a.Expires.IsZero() && bearerValue.MatchString(a.Proof) && a.Proof != g.Proof)
}

func (c *Connector) stageReceipt(b Binding, ack unbindReceipt) error {
	rec, err := readRecordFile(c.root)
	if err != nil || rec.BindingID != b.BindingID || !sameCloud(rec.Cloud, b.Cloud) || !ack.validFor(b.Cloud) {
		return unavailable()
	}
	b.Retiring = true
	b.Cloud.Operation = ack.Operation
	b.Cloud.NoAck = ack.Proof == ""
	rec.Binding = b
	if !b.Cloud.NoAck {
		rec.Receipts = append(rec.Receipts, ack)
	}
	return c.publishBinding(rec)
}

func (c *Connector) staged(b Binding) (bool, error) {
	if b.Cloud.NoAck {
		return true, nil
	}
	rec, err := readRecordFile(c.root)
	if err != nil {
		return false, err
	}
	for _, a := range rec.Receipts {
		if a.Proof != "" && a.Operation == b.Cloud.Operation && a.validFor(b.Cloud) {
			return true, nil
		}
	}
	return false, nil
}

// Never send cleared for a generation still present on disk. An ACK response
// can race a new binding or another staged receipt, so remove only its row.
func (c *Connector) sendReceipts(ctx context.Context) {
	c.life.Lock()
	rec, err := readRecordFile(c.root)
	if err == nil && len(rec.Receipts) != 0 {
		err = c.syncBindingRecord()
	}
	c.life.Unlock()
	if err != nil {
		return
	}
	for _, a := range rec.Receipts {
		if ctx.Err() != nil {
			return
		}
		if rec.Cloud != nil && a.ID == rec.Cloud.ID || !generationID.MatchString(a.ID) || !generationID.MatchString(a.Operation) {
			continue
		}
		if time.Now().Before(a.Expires) {
			res := bindingPost(ctx, a.API, "unbind-ack", a.Proof, object{"bindingId": a.ID, "operationId": a.Operation, "state": "cleared"})
			expired := res.code == 410 && res.body["error"] == "ack_expired"
			if !expired && !(res.code == 200 && res.matches(a.ID) && res.body["operationId"] == a.Operation && res.body["state"] == "cleared") {
				continue
			}
		}
		c.life.Lock()
		latest, e := readRecordFile(c.root)
		if e == nil && slices.Contains(latest.Receipts, a) {
			latest.Receipts = slices.DeleteFunc(latest.Receipts, func(row unbindReceipt) bool { return row == a })
			_ = config.WritePrivate(c.root, bindingFile, latest)
		}
		c.life.Unlock()
	}
}
