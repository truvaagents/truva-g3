package main

import (
	"fmt"
	"strconv"
)

// Per-pass work budgets are application policy. Framework phase, token and
// request deadlines remain configured through orchestration's own settings.
type scanLimits struct{ Pages, SourceFiles, Manifests, NoProgress, InventoryFiles int }

func (l scanLimits) effective() scanLimits {
	if l.Pages == 0 {
		l.Pages = 12
	}
	if l.SourceFiles == 0 {
		l.SourceFiles = 6
	}
	if l.Manifests == 0 {
		l.Manifests = 4
	}
	if l.NoProgress == 0 {
		l.NoProgress = 3
	}
	if l.InventoryFiles == 0 {
		l.InventoryFiles = 30000
	}
	return l
}
func loadScanLimits(lookup func(string) (string, bool)) (scanLimits, error) {
	limits := (scanLimits{}).effective()
	for _, field := range []struct {
		name  string
		value *int
		max   int
	}{{"PAGES_PER_PASS", &limits.Pages, 100}, {"SOURCE_FILES_PER_PASS", &limits.SourceFiles, 100}, {"MANIFESTS_PER_PASS", &limits.Manifests, 40}, {"NO_PROGRESS_PASSES", &limits.NoProgress, 10}, {"MAX_INVENTORY_FILES", &limits.InventoryFiles, 100000}} {
		name := "TRUVAG3_SECURITY_SCAN_" + field.name
		if raw, ok := lookup(name); ok {
			value, err := strconv.Atoi(raw)
			if err != nil || value < 1 || value > field.max {
				return scanLimits{}, fmt.Errorf("%s must be between 1 and %d", name, field.max)
			}
			*field.value = value
		}
	}
	return limits, nil
}
