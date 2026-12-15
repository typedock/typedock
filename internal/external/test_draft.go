package external

import (
	"context"
	"fmt"
	"strings"
)

// TestResult carries live connectivity and sample mapping diagnostics for an external source test.
type TestResult struct {
	Count       int      `json:"count"`
	SampleTitle string   `json:"sample_title,omitempty"`
	SampleSlug  string   `json:"sample_slug,omitempty"`
	SampleKeys  []string `json:"sample_keys,omitempty"`
	Warning     string   `json:"warning,omitempty"`
}

// TestDraft bypasses cache and tests an unsaved SourceInput (such as from the Admin New/Edit form).
// When existingID is provided and KeepExistingCredentials is true (and ClearCredentials is false),
// stored encrypted credentials for existingID are loaded as defaults and overlaid with any non-empty
// credentials supplied in in.Credentials.
func (s *Service) TestDraft(ctx context.Context, existingID string, in SourceInput) (*TestResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	provider := strings.TrimSpace(in.Provider)
	prov, ok := s.GetProvider(provider)
	if !ok {
		return nil, fmt.Errorf("unsupported provider %q", provider)
	}

	creds := map[string]string{}
	if existingID = strings.TrimSpace(existingID); existingID != "" && in.KeepExistingCredentials && !in.ClearCredentials {
		stored, err := s.loadCredentials(existingID)
		if err != nil {
			return nil, err
		}
		for k, v := range stored {
			creds[k] = v
		}
	}
	for k, v := range filterNonEmptyStrings(in.Credentials) {
		creds[k] = v
	}

	cfg := cloneStringMap(in.Config)
	mapping := cloneStringMap(in.FieldMapping)
	mountPath, _ := NormalizeMountPath(in.MountPath)

	draftSrc := &Source{
		ID:           existingID,
		Slug:         strings.TrimSpace(in.Slug),
		Name:         strings.TrimSpace(in.Name),
		Provider:     provider,
		Status:       "active",
		MountPath:    mountPath,
		Config:       cfg,
		FieldMapping: mapping,
	}

	pctx := s.buildProviderContext(ctx, draftSrc, creds, true, false, nil)
	res, err := prov.FetchList(pctx, QueryParams{Page: 1, PerPage: 10})
	if err != nil {
		return nil, err
	}
	out := &TestResult{}
	if res == nil || len(res.Items) == 0 {
		return out, nil
	}
	out.Count = len(res.Items)
	first := NormalizeItem(res.Items[0])
	out.SampleTitle = strings.TrimSpace(first.Title)
	out.SampleSlug = first.EffectivePath()
	if len(first.Raw) > 0 {
		out.SampleKeys = sortedMapKeys(first.Raw, 12)
	}
	if out.SampleTitle == "" {
		if len(out.SampleKeys) > 0 {
			out.Warning = fmt.Sprintf(`Fetched %d item(s), but "title" is empty — check Field Mapping JSON (available item keys: %s)`, out.Count, strings.Join(out.SampleKeys, ", "))
		} else {
			out.Warning = fmt.Sprintf(`Fetched %d item(s), but "title" is empty — check Field Mapping JSON`, out.Count)
		}
	}
	return out, nil
}
