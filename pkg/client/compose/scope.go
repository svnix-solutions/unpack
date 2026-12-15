package compose

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/svnix-solutions/unpack/pkg/api"
)

// ScopeExtensionKey marks a service as part of a scoped project: see ScopeProject.
const ScopeExtensionKey = "x-unpack-scope"

// ProjectScope is the x-unpack-scope extension: the project a service belongs to, and its name in that project's
// Compose file. It's written into the Compose file, so a deployment loaded again keeps it.
type ProjectScope struct {
	Project string `yaml:"project" json:"project" mapstructure:"project"`
	Service string `yaml:"service" json:"service" mapstructure:"service"`
}

// ScopeProject lets one Compose file be deployed several times to the same cluster, as different projects, such as
// an app's staging and production environments. Service names and service DNS are cluster-wide, so it names each
// service <project>-<service> and each named volume <project>-<volume>, and rewrites what refers to them.
//
// Containers of the project still reach each other by the names in the file: the machines' DNS answers a query for
// <service> or <service>.internal from a container of a scoped project with that project's service first. Volumes
// that are external or have an explicit 'name' are shared, as their name says, and aren't renamed.
//
// Call it on a loaded project, before planning. It fails if a new name isn't a valid service name.
func ScopeProject(project *types.Project) error {
	prefix := project.Name + "-"
	renamed := make(map[string]string, len(project.Services))
	for _, name := range slices.Sorted(maps.Keys(project.Services)) {
		svc := project.Services[name]
		if _, ok := svc.Extensions[ScopeExtensionKey]; ok {
			return fmt.Errorf("service '%s': %s is set by Unpack, not in the Compose file", name, ScopeExtensionKey)
		}
		newName := prefix + name
		if err := api.ValidateServiceName(newName); err != nil {
			if len(newName) > 63 {
				return fmt.Errorf("service '%s' would be named '%s', over 63 characters: use a shorter project name",
					name, newName)
			}
			return fmt.Errorf("service '%s' in project '%s': %w", name, project.Name, err)
		}
		renamed[name] = newName
	}

	services := make(types.Services, len(project.Services))
	for name, svc := range project.Services {
		svc.Name = renamed[name]
		if svc.Extensions == nil {
			svc.Extensions = types.Extensions{}
		}
		svc.Extensions[ScopeExtensionKey] = ProjectScope{Project: project.Name, Service: name}

		if len(svc.DependsOn) > 0 {
			deps := make(types.DependsOnConfig, len(svc.DependsOn))
			for dep, cfg := range svc.DependsOn {
				if n, ok := renamed[dep]; ok {
					dep = n
				}
				deps[dep] = cfg
			}
			svc.DependsOn = deps
		}
		for i, link := range svc.Links {
			target, alias, hasAlias := strings.Cut(link, ":")
			if n, ok := renamed[target]; ok {
				if !hasAlias {
					alias, hasAlias = target, true
				}
				svc.Links[i] = n + ":" + alias
			}
		}
		for i, from := range svc.VolumesFrom {
			target, mode, hasMode := strings.Cut(from, ":")
			if n, ok := renamed[target]; ok {
				svc.VolumesFrom[i] = n
				if hasMode {
					svc.VolumesFrom[i] += ":" + mode
				}
			}
		}
		svc.NetworkMode = renameServiceMode(svc.NetworkMode, renamed)
		svc.Ipc = renameServiceMode(svc.Ipc, renamed)
		svc.Pid = renameServiceMode(svc.Pid, renamed)

		services[renamed[name]] = svc
	}
	project.Services = services

	for key, vol := range project.Volumes {
		// Loading names a volume without an explicit name after its key.
		if vol.External || vol.Name != key {
			continue
		}
		vol.Name = prefix + key
		project.Volumes[key] = vol
	}
	return nil
}

// renameServiceMode renames the service in a "service:<name>" network, ipc or pid mode.
func renameServiceMode(mode string, renamed map[string]string) string {
	if target, ok := strings.CutPrefix(mode, types.ServicePrefix); ok {
		if n, ok := renamed[target]; ok {
			return types.ServicePrefix + n
		}
	}
	return mode
}

// projectScopeLabels returns the service labels that put a service in its project's DNS scope, if it has one.
func projectScopeLabels(service types.ServiceConfig) (map[string]string, error) {
	ext, ok := service.Extensions[ScopeExtensionKey]
	if !ok {
		return nil, nil
	}
	scope, ok := ext.(ProjectScope)
	if !ok {
		return nil, fmt.Errorf("invalid %s extension: expected {project, service}", ScopeExtensionKey)
	}
	if scope.Project == "" || scope.Service == "" {
		return nil, fmt.Errorf("invalid %s extension: project and service are required", ScopeExtensionKey)
	}
	if err := api.ValidateServiceName(scope.Service); err != nil {
		return nil, fmt.Errorf("invalid %s extension: %w", ScopeExtensionKey, err)
	}
	return map[string]string{api.LabelProject: scope.Project, api.LabelProjectService: scope.Service}, nil
}
