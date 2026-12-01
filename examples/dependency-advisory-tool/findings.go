package main

import (
	"sort"
	"strings"
)

// finding is one vulnerability affecting one checked component. Several OSV
// records that alias each other (a GO- and a GHSA- record for the same CVE)
// are reported as a single finding.
type finding struct {
	Ecosystem string `json:"ecosystem"`
	Component string `json:"component"`
	Version   string `json:"version"`
	Kind      string `json:"kind"`
	// Direct is omitted when the input does not say.
	Direct           *bool    `json:"direct,omitempty"`
	AdvisoryIDs      []string `json:"advisory_ids"`
	CVEIDs           []string `json:"cve_ids"`
	Summary          string   `json:"summary"`
	Severity         string   `json:"severity"`
	CVSSVector       string   `json:"cvss_vector"`
	FixedVersion     string   `json:"fixed_version"`
	AffectedPackages []string `json:"affected_packages"`
	URL              string   `json:"url"`
	Published        string   `json:"published"`
	Modified         string   `json:"modified"`
}

// buildFindings groups the advisory IDs matched for one component by alias and
// renders one finding per group. records holds the fetched details; an ID
// without a record yields a finding that carries the ID alone. withdrawn
// counts groups dropped because every record in them was fetched and withdrawn.
func buildFindings(c component, ids []string, records map[string]*osvRecord) (findings []finding, withdrawn int) {
	for _, group := range groupByAlias(ids, records) {
		f := finding{
			Ecosystem: c.Ecosystem, Component: c.Name, Version: c.Version, Kind: c.Kind, Direct: c.Direct,
			AdvisoryIDs: group, CVEIDs: []string{}, AffectedPackages: []string{},
		}
		order := orderFor(c.Ecosystem)
		cves := map[string]bool{}
		packages := map[string]bool{}
		known, allWithdrawn := 0, true
		// Go vulnerability database records carry the import paths and the
		// canonical pkg.go.dev link, so they are read first for Go. Elsewhere
		// GitHub records are read first: they carry the severity label.
		for _, id := range preferRecords(group, c.Ecosystem) {
			record := records[id]
			if record == nil {
				continue
			}
			known++
			if record.Withdrawn == "" {
				allWithdrawn = false
			}
			for _, alias := range append([]string{record.ID}, record.Aliases...) {
				if strings.HasPrefix(alias, "CVE-") {
					cves[alias] = true
				}
			}
			if f.Summary == "" {
				f.Summary = record.Summary
			}
			if f.Severity == "" {
				f.Severity = record.databaseString("severity")
			}
			if f.CVSSVector == "" {
				f.CVSSVector = cvssVector(record.Severity)
			}
			if f.URL == "" {
				f.URL = recordURL(record)
			}
			if f.Published == "" || (record.Published != "" && record.Published < f.Published) {
				f.Published = record.Published
			}
			if record.Modified > f.Modified {
				f.Modified = record.Modified
			}
			matching := affectedFor(record, c)
			if f.FixedVersion == "" {
				f.FixedVersion = displayVersion(c.Kind, fixedVersion(matching, c.upstream(), order))
			}
			for _, affected := range matching {
				for _, imported := range affected.imports() {
					if imported.Path != "" {
						packages[imported.Path] = true
					}
				}
			}
		}
		// Withdrawal can be asserted only for records that were fetched. If any
		// record of the group is unknown, the finding stays and carries its IDs.
		if known == len(group) && allWithdrawn {
			withdrawn++
			continue
		}
		f.CVEIDs = append(f.CVEIDs, sortedKeys(cves)...)
		f.AffectedPackages = append(f.AffectedPackages, sortedKeys(packages)...)
		findings = append(findings, f)
	}
	return findings, withdrawn
}

// groupByAlias partitions ids into sets of records that alias one another,
// directly or through a shared alias such as a CVE ID. Output is deterministic.
func groupByAlias(ids []string, records map[string]*osvRecord) [][]string {
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		if parent[x] == "" || parent[x] == x {
			parent[x] = x
			return x
		}
		root := find(parent[x])
		parent[x] = root
		return root
	}
	for _, id := range sorted {
		find(id)
		if record := records[id]; record != nil {
			for _, alias := range record.Aliases {
				if a, b := find(id), find(alias); a != b {
					parent[b] = a
				}
			}
		}
	}
	byRoot := map[string][]string{}
	var roots []string
	for _, id := range sorted {
		root := find(id)
		if _, ok := byRoot[root]; !ok {
			roots = append(roots, root)
		}
		byRoot[root] = append(byRoot[root], id)
	}
	groups := make([][]string, 0, len(roots))
	for _, root := range roots {
		groups = append(groups, dedupeSorted(byRoot[root]))
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i][0] < groups[j][0] })
	return groups
}

// preferRecords orders a group so the ecosystem's richest record is read first.
func preferRecords(ids []string, ecosystem string) []string {
	prefix := "GHSA-"
	if ecosystem == ecosystemGo {
		prefix = "GO-"
	}
	ordered := make([]string, 0, len(ids))
	for _, id := range ids {
		if strings.HasPrefix(id, prefix) {
			ordered = append(ordered, id)
		}
	}
	for _, id := range ids {
		if !strings.HasPrefix(id, prefix) {
			ordered = append(ordered, id)
		}
	}
	return ordered
}

// affectedFor returns the affected entries of a record that describe the
// checked component: same ecosystem, and the same package by that ecosystem's
// naming rules.
func affectedFor(record *osvRecord, c component) []osvAffected {
	var matching []osvAffected
	for _, affected := range record.Affected {
		if affected.Package.Ecosystem == c.Ecosystem && sameName(c, affected.Package.Name) {
			matching = append(matching, affected)
		}
	}
	return matching
}

// fixedVersion returns the fix that closes the affected range containing
// version. A record can hold several ranges (one per release line), so the
// fix is chosen by range, not by taking any fixed event. It returns "" when
// no range containing the version declares a fix, or when the ecosystem's
// order cannot place the version.
func fixedVersion(affected []osvAffected, version string, order versionOrder) string {
	best := ""
	for _, entry := range affected {
		for _, r := range entry.Ranges {
			if !order.rangeTypes[r.Type] {
				continue
			}
			introduced, open := "", false
			for _, event := range r.Events {
				switch {
				case event.Introduced != "":
					introduced, open = event.Introduced, true
				case event.Fixed != "":
					if open && order.contains(introduced, version, event.Fixed) {
						if best == "" {
							best = event.Fixed
						} else if c, ok := order.compare(event.Fixed, best); ok && c < 0 {
							best = event.Fixed
						}
					}
					open = false
				case event.LastAffected != "" || event.Limit != "":
					open = false
				}
			}
		}
	}
	return best
}

func cvssVector(severities []osvSeverity) string {
	// Prefer the newest CVSS version a record supplies.
	for _, kind := range []string{"CVSS_V4", "CVSS_V3", "CVSS_V2"} {
		for _, severity := range severities {
			if severity.Type == kind && severity.Score != "" {
				return severity.Score
			}
		}
	}
	return ""
}

func recordURL(record *osvRecord) string {
	if link := record.databaseString("url"); link != "" {
		return link
	}
	for _, reference := range record.References {
		if reference.Type == "ADVISORY" && reference.URL != "" {
			return reference.URL
		}
	}
	return "https://osv.dev/vulnerability/" + record.ID
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func dedupeSorted(values []string) []string {
	sort.Strings(values)
	out := values[:0]
	for i, value := range values {
		if i == 0 || value != values[i-1] {
			out = append(out, value)
		}
	}
	return out
}
