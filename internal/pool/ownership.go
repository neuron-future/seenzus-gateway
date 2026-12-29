package pool

// DeviceOwners is immutable once published. Every registered device is
// present, including devices with no visible entities. An empty value means
// shared or uncertain ownership. A nil map cannot prove absence.
type DeviceOwners map[string]string

func deviceOwners(devices, registry any) DeviceOwners {
	rows, ok := devices.([]any)
	entities, valid := registry.([]any)
	if !ok || !valid {
		return nil
	}
	owners := make(DeviceOwners, len(rows))
	for _, row := range rows {
		d := obj(row)
		id := str(d["id"])
		if _, duplicate := owners[id]; id == "" || duplicate {
			return nil
		}
		owners[id] = ""
		if entries, _ := d["config_entries"].([]any); len(entries) == 1 {
			owners[id] = str(entries[0])
		}
	}
	// Registries are fetched separately. Conflicting evidence from even a
	// hidden or disabled entity must never turn into an exclusive claim.
	for _, row := range entities {
		e := obj(row)
		if e == nil {
			return nil
		}
		id, owner := str(e["device_id"]), str(e["config_entry_id"])
		if _, exists := owners[id]; id != "" && (!exists || owners[id] != owner) {
			owners[id] = ""
		}
	}
	return owners
}

// ExclusiveDevices only considers the current exported catalog. Sources
// alone excludes disabled accounts and entries without visible entities.
func (s Snapshot) ExclusiveDevices(entry string) ([]string, bool) {
	if !s.Ready || s.Owners == nil || entry == "" {
		return nil, false
	}
	var ids []string
	for _, d := range s.Devices {
		if d.ID != "" && s.Owners[d.ID] == entry && len(d.Sources) == 1 && d.Sources[0].ID == entry {
			ids = append(ids, d.ID)
		}
	}
	return ids, true
}
