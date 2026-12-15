package mcp

import (
	"context"
	"math"
	"sort"
	"strconv"
	"time"
)

type series struct {
	Entity  string   `json:"entity_id"`
	Count   int      `json:"count"`
	Numeric int      `json:"numeric_count"`
	Min     *float64 `json:"min,omitempty"`
	Max     *float64 `json:"max,omitempty"`
	Mean    *float64 `json:"mean,omitempty"`
}

func history(ctx context.Context, call Call, a Object) (any, error) {
	end := time.Now().UTC()
	var err error
	if s, ok := a["end"].(string); ok {
		end, err = time.Parse(time.RFC3339, s)
		if err != nil {
			return nil, invalid()
		}
	}
	begin := end.Add(-time.Hour)
	if s, ok := a["start"].(string); ok {
		begin, err = time.Parse(time.RFC3339, s)
		if err != nil {
			return nil, invalid()
		}
	}
	if !end.After(begin) || end.Sub(begin) > 7*24*time.Hour {
		return nil, invalid()
	}
	args := Object{"id": a["id"], "start": begin.Format(time.RFC3339), "end": end.Format(time.RFC3339)}
	v, e := call(ctx, "device", "history", args)
	if e != nil {
		return nil, e
	}
	groups, ok := v.([][]Object)
	if !ok {
		return nil, invalid()
	}
	offset, count := intValue(a, "offset", 0), intValue(a, "limit", 20)
	rows := []Object{}
	stats := []series{}
	total := 0
	for _, group := range groups {
		s := series{}
		var low, high, mean float64
		for _, point := range group {
			entity, _ := point["entity_id"].(string)
			if entity == "" {
				continue
			}
			s.Entity = entity
			s.Count++
			if state, ok := point["state"].(string); ok {
				if n, err := strconv.ParseFloat(state, 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) {
					s.Numeric++
					if s.Numeric == 1 {
						low, high, mean = n, n, n
					} else {
						low = math.Min(low, n)
						high = math.Max(high, n)
						weight := 1 / float64(s.Numeric)
						mean = mean*(1-weight) + n*weight
					}
				}
			}
			if total >= offset && len(rows) < count {
				rows = append(rows, pick(point, "entity_id", "state", "last_changed", "last_updated"))
			}
			total++
		}
		if s.Count > 0 && len(stats) < 100 {
			if s.Numeric > 0 {
				s.Min, s.Max, s.Mean = &low, &high, &mean
			}
			stats = append(stats, s)
		}
	}
	sort.Slice(stats, func(i, j int) bool { return stats[i].Entity < stats[j].Entity })
	result := Object{"start": args["start"], "end": args["end"], "items": rows, "total": total, "offset": offset, "limit": count, "statistics": stats, "statistics_truncated": len(groups) > len(stats)}
	if offset+count < total {
		result["next_offset"] = offset + count
	}
	return result, nil
}
