package hub

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/elasticclaw/elasticclaw/pkg/types"
	v2 "github.com/elasticclaw/elasticclaw/pkg/types/v2"
)

// llmProviderNamePattern is the only shape a provider name may have in
// claws.llm_providers. It keeps model ids, key names and anything a shell or
// a notice could interpret out of the column and out of bootstrap.
var llmProviderNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// filterLLMProviderNames returns the names matching llmProviderNamePattern,
// in order, or nil when none does.
func filterLLMProviderNames(names []string) []string {
	var out []string
	for _, name := range names {
		if llmProviderNamePattern.MatchString(name) {
			out = append(out, name)
		}
	}
	return out
}

// parseClawLLMProviders decodes a stored llm_providers value and drops every
// name that does not match llmProviderNamePattern. ok is false for invalid
// JSON, which is logged without the value.
func parseClawLLMProviders(clawID, raw string) (providers []string, ok bool) {
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		log.Printf("[llm-providers] claw %s: ignoring invalid llm_providers value", shortID(clawID))
		return nil, false
	}
	return filterLLMProviderNames(names), true
}

// loadClawLLMProvidersRaw returns the claw's stored provider set, dropping
// names that do not match llmProviderNamePattern; nil for NULL, a missing
// row or invalid JSON. It is the only accessor bootstrap uses: a NULL or
// single-provider claw yields no extras, so its bootstrap stays unchanged.
func loadClawLLMProvidersRaw(db *sql.DB, clawID string) []string {
	var raw sql.NullString
	if err := db.QueryRow(`SELECT llm_providers FROM claws WHERE id=?`, clawID).Scan(&raw); err != nil || !raw.Valid {
		return nil
	}
	providers, _ := parseClawLLMProviders(clawID, raw.String)
	return providers
}

// loadClawStageModelsRaw returns the claw's stored claws.stage_models ids:
// nil for NULL (feature off), a missing row or invalid JSON (logged without
// the value); otherwise a non-nil slice, empty for "[]". Every entry is
// re-validated: non-strings, ids with surrounding whitespace and ids failing
// types.ParseStageModel are dropped, so a forged row never reaches bootstrap.
func loadClawStageModelsRaw(db *sql.DB, clawID string) []string {
	var raw sql.NullString
	if err := db.QueryRow(`SELECT stage_models FROM claws WHERE id=?`, clawID).Scan(&raw); err != nil || !raw.Valid {
		return nil
	}
	var entries []any
	if err := json.Unmarshal([]byte(raw.String), &entries); err != nil || entries == nil {
		log.Printf("[llm-providers] claw %s: ignoring invalid stage_models value", shortID(clawID))
		return nil
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		id, ok := entry.(string)
		if !ok || id != strings.TrimSpace(id) {
			continue
		}
		if _, err := types.ParseStageModel(id); err != nil {
			continue
		}
		ids = append(ids, id)
	}
	return ids
}

// clawLLMProvidersFromRow returns the provider set of a claw from columns
// already selected, without touching the database: the stored array (filtered
// like loadClawLLMProvidersRaw), or for NULL (and invalid JSON) the provider
// resolveClawLLMKey computes for the claw, or nil when that is empty too.
func clawLLMProvidersFromRow(cfg *types.HubConfig, clawID string, raw sql.NullString, llmKey, defaultModel string) []string {
	if raw.Valid {
		if providers, ok := parseClawLLMProviders(clawID, raw.String); ok {
			return providers
		}
	}
	return filterLLMProviderNames([]string{clawLLMKeyProvider(cfg, llmKey, defaultModel)})
}

// clawLLMKeyProvider is the provider resolveClawLLMKey attributes to a claw:
// the provider of its named key (the hub default key for an empty name), else
// the provider of its default model, else that of the hub default model.
func clawLLMKeyProvider(cfg *types.HubConfig, keyID, defaultModel string) string {
	provider := llmKeyEntryProvider(cfg, keyID)
	if provider == "" {
		provider = providerFromModel(defaultModel)
	}
	if provider == "" && cfg != nil {
		provider = providerFromModel(cfg.DefaultModel)
	}
	return provider
}

// llmKeyEntryProvider is the provider of the llm_keys entry a claw's key name
// selects (the first default key for an empty name), or "" when no entry
// matches.
func llmKeyEntryProvider(cfg *types.HubConfig, keyID string) string {
	if cfg == nil {
		return ""
	}
	for _, key := range cfg.LLMKeys {
		if key == nil {
			continue
		}
		if (keyID != "" && key.Name == keyID) || (keyID == "" && key.Default) {
			return strings.TrimSpace(key.Provider)
		}
	}
	return ""
}

// clawLLMProviders returns one claw's provider set as clawLLMProvidersFromRow
// computes it, or nil when the claw does not exist.
func (s *Server) clawLLMProviders(clawID string) []string {
	var raw sql.NullString
	var llmKey, defaultModel string
	if err := s.db.QueryRow(`SELECT llm_providers, COALESCE(llm_key,''), COALESCE(default_model,'') FROM claws WHERE id=?`, clawID).Scan(&raw, &llmKey, &defaultModel); err != nil {
		return nil
	}
	s.mu.RLock()
	cfg := s.hubCfg
	s.mu.RUnlock()
	return clawLLMProvidersFromRow(cfg, clawID, raw, llmKey, defaultModel)
}

// clawLLMProvidersForCreate returns the value for claws.llm_providers ("" =
// NULL), the value for claws.stage_models and the warnings to publish after
// the INSERT. providersJSON is a JSON array: the initial provider first, then
// the distinct providers of the present models on non-terminal stages,
// sorted. stageModelsJSON is the JSON array of the distinct, sorted, exact
// ids of those models that pass types.ParseStageModel; it is "[]" when there
// are none, never NULL (NULL is reserved for claws without a creation path).
// It takes s.mu.RLock to read s.hubCfg and releases it before returning;
// callers must not hold s.mu.
//
// Both values are creation-time snapshots (see the llm_providers and
// stage_models columns in db.go): only INSERT INTO claws writes them, so a
// later workflow edit never changes the providers or seeded stage ids of an
// existing or live claw. Stage switching reads stage models from the run's
// pinned workflow and these stored sets, never from the live workflow.
func (s *Server) clawLLMProvidersForCreate(defaultModel, llmKey string, stageModels []types.StageModelRef) (providersJSON, stageModelsJSON string, warnings []string) {
	s.mu.RLock()
	cfg := s.hubCfg
	s.mu.RUnlock()
	return llmProvidersForCreate(cfg, defaultModel, llmKey, stageModels)
}

// llmProvidersForCreate is clawLLMProvidersForCreate on a hub config snapshot.
func llmProvidersForCreate(cfg *types.HubConfig, defaultModel, llmKey string, stageModels []types.StageModelRef) (providersJSON, stageModelsJSON string, warnings []string) {
	var keys []*types.LLMKeyConfig
	if cfg != nil {
		keys = cfg.LLMKeys
	}
	// The initial model and key are resolved exactly as creation and
	// bootstrap resolve them, so the initial provider is the one the claw
	// actually starts on. A codex key with an openai/ model stays codex.
	model, key := resolveModelAndLLMKey(cfg, llmKey, defaultModel)
	active := resolveActiveProvider(keys, key)
	initial := active
	if !modelMatchesProvider(active, model) {
		initial = providerFromModel(model)
	}
	if !llmProviderNamePattern.MatchString(initial) {
		initial = ""
	}

	var stageProviders []string
	stageIDs := []string{}
	for _, ref := range stageModels {
		if !ref.Present || ref.Terminal {
			continue
		}
		provider, err := types.ParseStageModel(ref.Model)
		if err != nil || !llmProviderNamePattern.MatchString(provider) {
			log.Printf("[llm-providers] skipping invalid stage model in stage %q", ref.StageID)
			continue
		}
		if id := strings.TrimSpace(ref.Model); !slices.Contains(stageIDs, id) {
			stageIDs = append(stageIDs, id)
		}
		if provider != initial && !slices.Contains(stageProviders, provider) {
			stageProviders = append(stageProviders, provider)
		}
	}
	sort.Strings(stageProviders)
	sort.Strings(stageIDs)
	encodedIDs, _ := json.Marshal(stageIDs) // a []string always marshals
	stageModelsJSON = string(encodedIDs)

	var providers []string
	if initial != "" {
		providers = append(providers, initial)
	}
	providers = append(providers, stageProviders...)
	if len(providers) == 0 {
		return "", stageModelsJSON, nil
	}
	encoded, err := json.Marshal(providers)
	if err != nil {
		return "", stageModelsJSON, nil
	}
	if len(providers) < 2 {
		return string(encoded), stageModelsJSON, nil
	}
	for _, p := range stageProviders {
		if p == active {
			// Registered as the initial key's provider by today's bootstrap.
			continue
		}
		if reason := llmProviderWarningReason(keys, key, p, active); reason != "" {
			warnings = append(warnings, fmt.Sprintf("[hub] Model provider %q from the workflow is not set up in this agent: %s", p, reason))
		}
	}
	return string(encoded), stageModelsJSON, warnings
}

// llmProviderWarningReason explains why the extra provider p of a
// multi-provider claw will not be registered in OpenClaw next to the active
// (initial key's) provider, or returns "" when it will be. It mirrors
// extraLLMProviders and never names a key.
func llmProviderWarningReason(keys []*types.LLMKeyConfig, selectedKeyName, p, active string) string {
	if canonicalModelProvider(p) == canonicalModelProvider(active) {
		return "it would share the OpenAI runtime with the initial codex key; CLI runtimes are not supported."
	}
	if _, ok := openClawExtraAPIKeyProfiles[p]; !ok {
		return "registering this provider is not supported yet."
	}
	switch _, status := providerKey(keys, selectedKeyName, p); status {
	case providerKeyNone:
		return "no LLM key for this provider is configured."
	case providerKeyNoAPIKey:
		return "its LLM key has no API key."
	}
	return ""
}

// llmProvidersArg binds a clawLLMProvidersForCreate value: SQL NULL for "".
func llmProvidersArg(providersJSON string) any {
	if providersJSON == "" {
		return nil
	}
	return providersJSON
}

// publishLLMProviderWarnings logs each warning and posts it as a hub notice
// on the claw. Called after the INSERT, without s.mu held: it queries the
// database and broadcasts.
func (s *Server) publishLLMProviderWarnings(clawID string, warnings []string) {
	for _, w := range warnings {
		log.Printf("[llm-providers] claw %s: %s", shortID(clawID), w)
		s.publishHubNotice(clawID, w)
	}
}

// pipelineYAMLStageModels returns the stage models of a v1 pipeline YAML, or
// nil (with a static log line, never the parser error) when it does not parse.
// Creation stays lenient: a broken pipeline never blocks a claw here.
func pipelineYAMLStageModels(pipelineYAML string) []types.StageModelRef {
	if strings.TrimSpace(pipelineYAML) == "" {
		return nil
	}
	refs, err := types.PipelineStageModels(pipelineYAML)
	if err != nil {
		log.Printf("[llm-providers] skipping stage models: pipeline YAML does not parse")
		return nil
	}
	return refs
}

// workflowStageModels returns the stage models of a workflow: v2 states from
// its raw config, v1 stages from the effective pipeline YAML. Errors yield nil
// with a static log line.
func workflowStageModels(wf *types.WorkflowConfig) []types.StageModelRef {
	if wf == nil {
		return nil
	}
	if isWorkflowV2(wf) {
		parsed, err := v2.ParseWorkflow([]byte(wf.RawConfig))
		if err != nil {
			log.Printf("[llm-providers] skipping stage models: workflow %q does not parse", wf.Name)
			return nil
		}
		return parsed.StageModels()
	}
	pipelineYAML, err := effectiveWorkflowPipelineYAML(wf)
	if err != nil {
		log.Printf("[llm-providers] skipping stage models: workflow %q pipeline does not resolve", wf.Name)
		return nil
	}
	return pipelineYAMLStageModels(pipelineYAML)
}
