package flow

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func reserved(key string) bool {
	return key == "connect/mqtt/service-mosquitto" || key == "connect/matter/service-matter-server"
}

func domainEntries(entries []map[string]any, domain string) []string {
	var ids []string
	for _, m := range entries {
		if str(m, "domain") == domain {
			ids = append(ids, str(m, "entry_id"))
		}
	}
	return ids
}

// Public registry records contain no broker credentials. After an ambiguous
// final POST, compare live entry IDs against the pre-flow baseline. Identify
// candidates with the engine's atomically saved private registry; none of its
// values enter a response or a log.
func reconcileManaged(ctx context.Context, c *engine.Client, domain string, before []string, data map[string]any) (string, error) {
	ctx, done := context.WithTimeout(ctx, 15*time.Second)
	defer done()
	for {
		live, err := List(ctx, c)
		if err != nil {
			return "", err
		}
		var candidates []string
		for _, id := range domainEntries(live, domain) {
			if !slices.Contains(before, id) {
				candidates = append(candidates, id)
			}
		}
		if len(candidates) == 0 {
			return "", nil
		}
		id, complete, err := matchRegistry(c.Root, domain, data, candidates)
		if err != nil {
			return "", err
		}
		if complete {
			return id, nil
		}
		select {
		case <-ctx.Done():
			return "", config.NewError(4, "registry_pending", "The engine has not persisted the new configuration entries; retry this service operation")
		case <-time.After(250 * time.Millisecond):
		}
	}
}

type registryEntry struct {
	ID         string         `json:"entry_id"`
	Domain     string         `json:"domain"`
	Source     string         `json:"source"`
	DisabledBy string         `json:"disabled_by"`
	Data       map[string]any `json:"data"`
}

func readRegistry(base string) ([]registryEntry, error) {
	root, err := os.OpenRoot(filepath.Join(base, "engine"))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(".storage/core.config_entries")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var records struct {
		Data struct {
			Entries []registryEntry `json:"entries"`
		} `json:"data"`
	}
	if err = json.NewDecoder(io.LimitReader(f, 64<<20)).Decode(&records); err != nil || records.Data.Entries == nil {
		return nil, errors.New("unreadable engine configuration registry")
	}
	return records.Data.Entries, nil
}

// DisabledOnDisk distinguishes a durable registry update from the in-memory
// acknowledgement. A removed entry is also terminal for its original ID.
func DisabledOnDisk(base, domain, id string, expectPresent bool) (bool, error) {
	records, err := readRegistry(base)
	if err != nil || records == nil {
		return false, err
	}
	for _, entry := range records {
		if entry.ID == id {
			if entry.Domain != domain {
				return false, config.NewError(3, "service_ownership_unconfirmed", "The configuration entry no longer belongs to this companion")
			}
			return entry.DisabledBy != "", nil
		}
	}
	return !expectPresent, nil
}

func matchRegistry(base, domain string, want map[string]any, ids []string) (string, bool, error) {
	records, err := readRegistry(base)
	if err != nil {
		return "", false, err
	}
	var match string
	seen := map[string]bool{}
	for _, r := range records {
		if r.Domain != domain || !slices.Contains(ids, r.ID) {
			continue
		}
		seen[r.ID] = true
		if r.Source != "user" {
			continue
		}
		same := false
		switch domain {
		case "mqtt":
			same = str(r.Data, "broker") == "mosquitto" && r.Data["port"] == float64(1883) && str(want, "username") != "" && str(r.Data, "username") == str(want, "username") && str(want, "password") != "" && str(r.Data, "password") == str(want, "password")
		case "matter":
			same = str(want, "url") != "" && str(r.Data, "url") == str(want, "url")
		}
		if same {
			if match != "" {
				return "", false, config.NewError(3, "ambiguous_service", "Multiple entries match the managed service; review the integration list")
			}
			match = r.ID
		}
	}
	return match, len(seen) == len(ids), nil
}
