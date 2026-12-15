package agent

import (
	"encoding/json"
	"time"

	"github.com/joaovescudero/drover/internal/model"
)

type Usage = model.Usage

type rateWindow struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    int64    `json:"resetsAt"`
	Status      string   `json:"status"`
}

type rateLimitInfo struct {
	Status         string                `json:"status"`
	ResetsAt       int64                 `json:"resetsAt"`
	RateLimitType  string                `json:"rateLimitType"`
	Utilization    *float64              `json:"utilization"`
	UnifiedWindows map[string]rateWindow `json:"unifiedWindows"`
}

func pct(v float64) float64 {
	if v <= 1 {
		return v * 100
	}
	return v
}

func unixTime(s int64) time.Time {
	if s <= 0 {
		return time.Time{}
	}
	if s > 1e12 {
		return time.UnixMilli(s).UTC()
	}
	return time.Unix(s, 0).UTC()
}

func ParseRateLimit(raw json.RawMessage) *Usage {
	var info rateLimitInfo
	if len(raw) == 0 || json.Unmarshal(raw, &info) != nil {
		return nil
	}
	u := &Usage{Window: info.RateLimitType, Status: info.Status, ResetsAt: unixTime(info.ResetsAt), At: time.Now().UTC()}
	if info.Utilization != nil {
		u.Pct, u.HasPct = pct(*info.Utilization), true
	}
	if info.RateLimitType == "five_hour" {
		u.FiveHourResetsAt, u.FiveHourStatus = unixTime(info.ResetsAt), info.Status
		if info.Utilization != nil {
			u.FiveHourPct, u.FiveHourHasPct = u.Pct, true
		}
	}
	if model.IsSevenDay(info.RateLimitType) {
		u.SevenDayResetsAt, u.SevenDayStatus = unixTime(info.ResetsAt), info.Status
		if info.Utilization != nil {
			u.SevenDayPct, u.SevenDayHasPct = u.Pct, true
		}
	}
	sevenFromWindows := u.SevenDayHasPct
	for name, w := range info.UnifiedWindows {
		if name == "five_hour" {
			if t := unixTime(w.ResetsAt); !t.IsZero() {
				u.FiveHourResetsAt = t
			}
			if w.Status != "" {
				u.FiveHourStatus = w.Status
			}
			if w.Utilization != nil {
				u.FiveHourPct, u.FiveHourHasPct = pct(*w.Utilization), true
			}
		}
		if model.IsSevenDay(name) && w.Utilization != nil {
			if p := pct(*w.Utilization); !sevenFromWindows || p > u.SevenDayPct {
				sevenFromWindows = true
				u.SevenDayPct, u.SevenDayHasPct = p, true
				u.SevenDayResetsAt, u.SevenDayStatus = unixTime(w.ResetsAt), w.Status
			}
		}
		if w.Utilization == nil {
			continue
		}
		p := pct(*w.Utilization)
		if !u.HasPct || p > u.Pct {
			u.Pct, u.HasPct, u.Window = p, true, name
			if t := unixTime(w.ResetsAt); !t.IsZero() {
				u.ResetsAt = t
			}
		}
		if w.Status == "rejected" || (w.Status == "allowed_warning" && u.Status != "rejected") {
			u.Status = w.Status
		}
	}
	for name, w := range info.UnifiedWindows {
		if model.IsSevenDay(name) && w.Status == "rejected" {
			u.SevenDayStatus = "rejected"
			if t := unixTime(w.ResetsAt); !t.IsZero() && u.SevenDayResetsAt.IsZero() {
				u.SevenDayResetsAt = t
			}
		}
	}
	if u.Status == "" && !u.HasPct {
		return nil
	}
	return u
}

func mergeUsage(prev, next *Usage) *Usage { return model.MergeUsage(prev, next, next.At) }
