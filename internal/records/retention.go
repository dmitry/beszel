package records

import (
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/henrygd/beszel/internal/hub/utils"
)

// RecordTypes lists the stats record types from finest to coarsest.
var RecordTypes = []string{"1m", "10m", "20m", "120m", "480m", "24h"}

// defaultRetention is how long each record type is kept by default.
// The web UI chart ranges are built on these values.
var defaultRetention = map[string]time.Duration{
	"1m":   time.Hour,
	"10m":  12 * time.Hour,
	"20m":  24 * time.Hour,
	"120m": 7 * 24 * time.Hour,
	"480m": 30 * 24 * time.Hour,
	"24h":  5 * 365 * 24 * time.Hour,
}

var (
	retention     map[string]time.Duration
	retentionOnce sync.Once
)

// Retention returns how long records of a type are kept. RETENTION_<TYPE>
// (for example RETENTION_1M=7d) keeps a type longer than the default, so
// older periods can be viewed in more detail. Shorter values are ignored,
// because the chart ranges need the default retention.
func Retention(recordType string) time.Duration {
	retentionOnce.Do(loadRetention)
	return retention[recordType]
}

func loadRetention() {
	retention = make(map[string]time.Duration, len(defaultRetention))
	for recordType, keep := range defaultRetention {
		retention[recordType] = keep
		key := "RETENTION_" + strings.ToUpper(recordType)
		value, exists := utils.GetEnv(key)
		if !exists {
			continue
		}
		configured, err := parseRetention(value)
		switch {
		case err != nil:
			slog.Warn("Invalid "+key, "value", value, "err", err)
		case configured < keep:
			slog.Warn(key+" is shorter than the default and is ignored", "value", value, "default", keep)
		default:
			retention[recordType] = configured
			slog.Info(key, "retention", configured)
		}
	}
}

// parseRetention parses a Go duration, or a number of days (d), weeks (w) or years (y).
func parseRetention(value string) (time.Duration, error) {
	units := map[byte]time.Duration{'d': 24 * time.Hour, 'w': 7 * 24 * time.Hour, 'y': 365 * 24 * time.Hour}
	if n := len(value); n > 1 {
		if unit, ok := units[value[n-1]]; ok {
			count, err := strconv.ParseFloat(value[:n-1], 64)
			if err == nil && count > 0 {
				return time.Duration(count * float64(unit)), nil
			}
		}
	}
	return time.ParseDuration(value)
}
