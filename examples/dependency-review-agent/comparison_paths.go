package main

// manifestRenames pairs paths using the pinned PR's rename metadata or a unique
// unchanged Git blob. Matching advisory IDs alone cannot establish a file move:
// independent modules often use the same dependencies.
func (s *repositoryScan) manifestRenames(head, base string) (map[string]string, map[string]bool) {
	paired, uncertain := map[string]string{}, map[string]bool{}
	if base == "" || head == base {
		return paired, uncertain
	}
	files, complete := map[string]map[string]scanFile{}, map[string]bool{}
	for _, revision := range s.Revisions {
		files[revision.SHA] = map[string]scanFile{}
		complete[revision.SHA] = revision.Done && !revision.Limited
		for _, file := range revision.Files {
			files[revision.SHA][file.Path] = file
		}
	}
	absent := func(sha, name string) bool {
		_, exists := files[sha][name]
		return complete[sha] && !exists
	}
	added, removed := map[string]scanFile{}, map[string]scanFile{}
	for _, revision := range s.Revisions {
		for _, file := range revision.Files {
			if !isManifest(file.Path) || !regularFile(file.Mode) {
				continue
			}
			if revision.SHA == head && absent(base, file.Path) {
				added[file.Path] = file
			}
			if revision.SHA == base && absent(head, file.Path) {
				removed[file.Path] = file
			}
		}
	}
	for current, previous := range s.Renames {
		if _, exists := added[current]; !exists {
			continue
		}
		if _, exists := removed[previous]; exists {
			paired[current] = previous
			delete(added, current)
			delete(removed, previous)
		}
	}
	// Index both sides before pairing, so duplicate blobs cannot be matched
	// arbitrarily by map iteration order.
	headBlobs, baseBlobs := map[string][]string{}, map[string][]string{}
	for name, file := range added {
		if commitSHA.MatchString(file.BlobSHA) {
			key := manifestType(name) + "/" + file.BlobSHA
			headBlobs[key] = append(headBlobs[key], name)
		}
	}
	for name, file := range removed {
		if commitSHA.MatchString(file.BlobSHA) {
			key := manifestType(name) + "/" + file.BlobSHA
			baseBlobs[key] = append(baseBlobs[key], name)
		}
	}
	for key, current := range headBlobs {
		previous := baseBlobs[key]
		if len(current) == 1 && len(previous) == 1 {
			paired[current[0]] = previous[0]
			delete(added, current[0])
			delete(removed, previous[0])
		}
	}
	// Revision-only calls have no GitHub rename metadata, and a PR listing can
	// be paginated. Withhold change claims for remaining possible moves rather
	// than interpreting an unpaired path as a fixed/new vulnerability.
	addedKinds, removedKinds := map[string]bool{}, map[string]bool{}
	for name := range added {
		addedKinds[manifestType(name)] = true
	}
	for name := range removed {
		removedKinds[manifestType(name)] = true
	}
	for name := range added {
		uncertain[name] = removedKinds[manifestType(name)]
	}
	for name := range removed {
		uncertain[name] = addedKinds[manifestType(name)]
	}
	return paired, uncertain
}
