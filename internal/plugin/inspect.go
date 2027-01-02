package plugin

import (
	"errors"
	"io"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
)

const maxInspectEntryBytes = 512 << 10

var (
	reSourceProviderCall = regexp.MustCompile(`\bctx\.registerSourceProvider\s*\(\s*["']([a-zA-Z0-9_-]+)["']`)
	reSourceProviderAny  = regexp.MustCompile(`\bctx\.registerSourceProvider\s*\(`)
	reBlockCall          = regexp.MustCompile(`\bctx\.register(?:Block|Component)\s*\(\s*["']([a-zA-Z0-9_-]+)["']`)
	reBlockAny           = regexp.MustCompile(`\bctx\.register(?:Block|Component)\s*\(`)
	reRedirectAny        = regexp.MustCompile(`\bctx\.(?:add|register)RedirectResolver\s*\(`)
	reReaderAny          = regexp.MustCompile(`\bctx\.registerReaderResolver\s*\(`)
	rePublicRouteAny     = regexp.MustCompile(`\bctx\.registerRoute\s*\(`)
	reAdminUIAny         = regexp.MustCompile(`\bctx\.registerAdmin(?:Menu|Route)\s*\(`)
	reEventHookAny       = regexp.MustCompile(`\bctx\.on\s*\(`)
)

// InspectManifestCapabilities inspects a plugin's manifest and (when available) its JS entry file
// to infer its extension points even before the plugin is enabled.
func InspectManifestCapabilities(man *Manifest) PluginCapabilities {
	var caps PluginCapabilities
	if man == nil {
		return caps
	}
	if len(man.ReaderScopes) > 0 {
		caps.HasReaderAuth = true
	}

	if !man.Native && man.Dir != "" && man.Entry != "" {
		if entryPath, err := resolveContainedPluginPath(man.Dir, man.Entry); err == nil {
			if src, readErr := readLimitedFile(entryPath, maxInspectEntryBytes); readErr == nil && len(src) > 0 {
				text := string(src)
				if matches := reSourceProviderCall.FindAllStringSubmatch(text, -1); len(matches) > 0 {
					caps.HasSource = true
					for _, m := range matches {
						if len(m) > 1 {
							caps.SourceProviders = appendUniqueSorted(caps.SourceProviders, m[1])
						}
					}
				} else if reSourceProviderAny.MatchString(text) {
					caps.HasSource = true
				}

				if matches := reBlockCall.FindAllStringSubmatch(text, -1); len(matches) > 0 {
					caps.HasBlocks = true
					for _, m := range matches {
						if len(m) > 1 {
							caps.Components = appendUniqueSorted(caps.Components, m[1])
						}
					}
				} else if reBlockAny.MatchString(text) {
					caps.HasBlocks = true
				}

				if reRedirectAny.MatchString(text) {
					caps.HasRedirect = true
				}
				if reReaderAny.MatchString(text) {
					caps.HasReaderAuth = true
				}
				if rePublicRouteAny.MatchString(text) {
					caps.HasPublicRoute = true
				}
				if reAdminUIAny.MatchString(text) {
					caps.HasAdminUI = true
				}
				if reEventHookAny.MatchString(text) {
					caps.HasEventHooks = true
				}
			}
		}
	}

	return caps
}

func appendUniqueSorted(list []string, item string) []string {
	item = strings.TrimSpace(item)
	if item == "" || slices.Contains(list, item) {
		return list
	}
	list = append(list, item)
	sort.Strings(list)
	return list
}

func readLimitedFile(path string, maxBytes int64) (data []byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, f.Close())
	}()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}
