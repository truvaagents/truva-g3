package main

import (
	"context"

	"github.com/truvaagents/truva-g3/core"
)

const advisoryTool = "dependency-advisory-tool"
const manifestCheck = "check_manifest_advisories"
const repositoryTool = "github-repository-tool"

// This is a dispatch policy for registry entries. The tool owns the capabilities.
var repositoryReads = map[string]bool{
	"read_repository_file": true, "read_repository_file_range": false,
	"search_repository_text": false, "find_repository_files": true, "list_repository_files": false,
}

type readDiscovery struct {
	core.Discovery
	namespace string
}

func inReadNamespace(service *core.ServiceInfo, namespace string) bool {
	registered, _ := service.Metadata["namespace"].(string)
	return registered == namespace
}

func (d readDiscovery) filter(services []*core.ServiceInfo, err error) ([]*core.ServiceInfo, error) {
	var out []*core.ServiceInfo
	for _, service := range services {
		if service == nil || (service.Name != repositoryTool && service.Name != advisoryTool) || !inReadNamespace(service, d.namespace) {
			continue
		}
		copy := *service
		copy.Capabilities = nil
		for _, cap := range service.Capabilities {
			if !cap.Internal && ((service.Name == repositoryTool && repositoryReads[cap.Name]) || (service.Name == advisoryTool && cap.Name == manifestCheck)) {
				copy.Capabilities = append(copy.Capabilities, cap)
			}
		}
		if len(copy.Capabilities) > 0 {
			out = append(out, &copy)
		}
	}
	return out, err
}

func (d readDiscovery) Discover(ctx context.Context, filter core.DiscoveryFilter) ([]*core.ServiceInfo, error) {
	return d.filter(d.Discovery.Discover(ctx, filter))
}

func (d readDiscovery) FindService(ctx context.Context, name string) ([]*core.ServiceInfo, error) {
	return d.filter(d.Discovery.FindService(ctx, name))
}

func (d readDiscovery) FindByCapability(ctx context.Context, capability string) ([]*core.ServiceInfo, error) {
	return d.filter(d.Discovery.FindByCapability(ctx, capability))
}
