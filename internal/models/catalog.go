// Package models 管理 Command Code 可用模型配置、官网 Go 订阅缓存与双配置文件轮转。
package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	CurrentFileName      = "models_current.json"
	PreviousFileName     = "models_previous.json"
	CacheFileName        = "models_cache.json"
	CatalogPath          = "/provider/v1/models?view=client"
	CurrentSchemaVersion = 2

	SourceHardcoded = "hardcoded"
	SourceRemoteGo  = "remote-go"
)

// ModelEntry 描述一条网关模型配置。
type ModelEntry struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	ContextLength   int    `json:"context_length,omitempty"`
	MaxOutputTokens int    `json:"max_output_tokens,omitempty"`
	MinimumPlan     string `json:"minimum_plan,omitempty"`
	Source          string `json:"source"`
	Enabled         bool   `json:"enabled"`
}

// ConfigFile 对应落盘到 models_current.json 与 models_previous.json 的完整结构。
type ConfigFile struct {
	SchemaVersion int          `json:"schema_version"`
	UpdatedAt     time.Time    `json:"updated_at"`
	Models        []ModelEntry `json:"models"`
}

// CatalogCache 保存从 Command Code 官网拉取的 Go 订阅模型列表缓存（models_cache.json）。
type CatalogCache struct {
	UpdatedAt      time.Time    `json:"updated_at"`
	CatalogVersion string       `json:"catalog_version,omitempty"`
	Models         []ModelEntry `json:"models"`
}

// V1Model 对应 OpenAI GET /v1/models 的返回元素格式。
type V1Model struct {
	ID            string `json:"id"`
	Object        string `json:"object"`
	Created       int64  `json:"created"`
	OwnedBy       string `json:"owned_by"`
	ContextWindow int    `json:"context_window,omitempty"`
}

// Manager 负责线程安全地加载、轮转双配置文件、管理官网 Go 模型缓存与校验放行。
type Manager struct {
	mu          sync.RWMutex
	dir         string
	httpClient  *http.Client
	apiBaseURL  string
	cfg         ConfigFile
	loadWarning string
}

// NewManager 初始化模型配置管理器并自动加载或创建 models_current.json。
func NewManager(configDir string, httpClient *http.Client, apiBaseURL string) (*Manager, error) {
	if strings.TrimSpace(configDir) == "" {
		return nil, errors.New("configDir 不能为空")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	base := strings.TrimRight(strings.TrimSpace(apiBaseURL), "/")
	if base == "" {
		base = "https://api.commandcode.ai"
	}
	m := &Manager{
		dir:        configDir,
		httpClient: httpClient,
		apiBaseURL: base,
	}
	if err := m.Load(); err != nil {
		return nil, err
	}
	return m, nil
}

// CurrentPath 返回本次生效的模型配置文件路径。
func (m *Manager) CurrentPath() string { return filepath.Join(m.dir, CurrentFileName) }

// PreviousPath 返回上一次备份的模型配置文件路径。
func (m *Manager) PreviousPath() string { return filepath.Join(m.dir, PreviousFileName) }

// CachePath 返回官网 Go 模型缓存文件路径。
func (m *Manager) CachePath() string { return filepath.Join(m.dir, CacheFileName) }

// Load 读取 models_current.json；若不存在则仅以内置三款核心模型初始化。
// 读取旧版本配置时会自动清理旧版同步的全量模型与别名，仅保留三款核心模型。
func (m *Manager) Load() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	raw, err := os.ReadFile(m.CurrentPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			initCfg := ConfigFile{
				SchemaVersion: CurrentSchemaVersion,
				UpdatedAt:     time.Now(),
				Models:        HardcodedCoreModels(),
			}
			if wErr := m.writeAtomic(m.CurrentPath(), initCfg); wErr != nil {
				return wErr
			}
			m.cfg = initCfg
			return nil
		}
		return fmt.Errorf("读取模型配置失败: %w", err)
	}

	var cfg ConfigFile
	recovered := false
	if err := json.Unmarshal(raw, &cfg); err != nil {
		// 备份损坏的当前配置，优先尝试从上一次配置恢复，无可用备份再兜底内置核心模型。
		_ = writeRawAtomic(m.dir, m.CurrentPath()+".corrupt", raw)
		if prevCfg, ok := m.tryReadConfigFile(m.PreviousPath()); ok {
			cfg = prevCfg
			m.loadWarning = fmt.Sprintf("%s 损坏（%v），已自动从 %s 恢复", CurrentFileName, err, PreviousFileName)
		} else {
			cfg = ConfigFile{
				SchemaVersion: CurrentSchemaVersion,
				UpdatedAt:     time.Now(),
				Models:        HardcodedCoreModels(),
			}
			m.loadWarning = fmt.Sprintf("%s 损坏（%v）且无可用备份，已重置为内置核心模型", CurrentFileName, err)
		}
		recovered = true
	}
	norm := normalizeEntries(cfg.Models)
	stripLegacyRemote := cfg.SchemaVersion < CurrentSchemaVersion
	upgraded, changed := upgradeEntries(HardcodedCoreModels(), norm, stripLegacyRemote)
	if recovered || stripLegacyRemote || changed {
		cfg.SchemaVersion = CurrentSchemaVersion
		cfg.Models = upgraded
		cfg.UpdatedAt = time.Now()
		if wErr := m.writeAtomic(m.CurrentPath(), cfg); wErr != nil {
			return wErr
		}
	} else {
		cfg.Models = upgraded
	}
	m.cfg = cfg
	return nil
}

// LoadWarning 返回最近一次 Load 触发损坏兜底恢复时的告警说明（无则为空）。
func (m *Manager) LoadWarning() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.loadWarning
}

func (m *Manager) tryReadConfigFile(path string) (ConfigFile, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ConfigFile{}, false
	}
	var cfg ConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return ConfigFile{}, false
	}
	return cfg, true
}

// HasPrevious 判断是否存在上一次保存的模型配置文件。
func (m *Manager) HasPrevious() bool {
	_, err := os.Stat(m.PreviousPath())
	return err == nil
}

// RestorePrevious 将 models_previous.json 恢复为当前配置（同时把当前配置交换保存为上一次）。
func (m *Manager) RestorePrevious() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	raw, err := os.ReadFile(m.PreviousPath())
	if err != nil {
		return fmt.Errorf("读取上一次模型配置失败: %w", err)
	}
	var prev ConfigFile
	if err := json.Unmarshal(raw, &prev); err != nil {
		return fmt.Errorf("解析上一次模型配置失败: %w", err)
	}
	norm := normalizeEntries(prev.Models)
	upgraded, _ := upgradeEntries(HardcodedCoreModels(), norm, prev.SchemaVersion < CurrentSchemaVersion)
	prev.SchemaVersion = CurrentSchemaVersion
	prev.Models = upgraded
	prev.UpdatedAt = time.Now()
	return m.saveLocked(prev)
}

// Snapshot 返回当前内存配置的只读副本。
func (m *Manager) Snapshot() ConfigFile {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := ConfigFile{
		SchemaVersion: m.cfg.SchemaVersion,
		UpdatedAt:     m.cfg.UpdatedAt,
		Models:        make([]ModelEntry, len(m.cfg.Models)),
	}
	copy(out.Models, m.cfg.Models)
	return out
}

// AllowedCount 返回当前已放行的模型数量及总模型数量。
func (m *Manager) AllowedCount() (enabled, total int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	total = len(m.cfg.Models)
	for _, item := range m.cfg.Models {
		if item.Enabled {
			enabled++
		}
	}
	return enabled, total
}

// ResolveAllowed 严格校验请求模型 ID 是否处于当前放行列表（先区分大小写，再忽略大小写匹配）。
func (m *Manager) ResolveAllowed(requested string) (string, bool) {
	req := strings.TrimSpace(requested)
	if req == "" {
		return "", false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	for _, item := range m.cfg.Models {
		if item.Enabled && item.ID == req {
			return item.ID, true
		}
	}
	for _, item := range m.cfg.Models {
		if item.Enabled && strings.EqualFold(item.ID, req) {
			return item.ID, true
		}
	}
	return "", false
}

// AllowedV1Models 返回供 GET /v1/models 响应的已放行模型列表。
func (m *Manager) AllowedV1Models() []V1Model {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]V1Model, 0, len(m.cfg.Models))
	for _, item := range m.cfg.Models {
		if !item.Enabled {
			continue
		}
		out = append(out, V1Model{
			ID:            item.ID,
			Object:        "model",
			Created:       0,
			OwnedBy:       "command-code",
			ContextWindow: item.ContextLength,
		})
	}
	return out
}

// SetEnabled 更新指定模型的放行状态，并轮转保存双配置文件。
func (m *Manager) SetEnabled(id string, enabled bool) error {
	updated, err := m.SetManyEnabled([]string{id}, enabled)
	if err != nil {
		return err
	}
	if updated == 0 {
		return fmt.Errorf("未找到模型: %s", id)
	}
	return nil
}

// SetManyEnabled 批量更新多款模型的放行状态，仅轮转保存一次双配置文件。
func (m *Manager) SetManyEnabled(ids []string, enabled bool) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	targets := make(map[string]bool, len(ids))
	for _, id := range ids {
		if clean := strings.TrimSpace(id); clean != "" {
			targets[strings.ToLower(clean)] = true
		}
	}
	if len(targets) == 0 {
		return 0, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	next := m.cloneCfgLocked()
	updated := 0
	changed := false
	for i := range next.Models {
		if targets[strings.ToLower(next.Models[i].ID)] {
			updated++
			if next.Models[i].Enabled != enabled {
				next.Models[i].Enabled = enabled
				changed = true
			}
		}
	}
	if updated == 0 || !changed {
		return updated, nil
	}
	next.UpdatedAt = time.Now()
	if err := m.saveLocked(next); err != nil {
		return 0, err
	}
	return updated, nil
}

// AddModelsFromCache 将用户在浮窗中多选的模型批量加入当前配置（默认不放行），并轮转双配置文件。
func (m *Manager) AddModelsFromCache(entries []ModelEntry) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	next := m.cloneCfgLocked()
	exists := make(map[string]bool, len(next.Models))
	for _, item := range next.Models {
		exists[strings.ToLower(item.ID)] = true
	}

	added := 0
	for _, raw := range entries {
		id := strings.TrimSpace(raw.ID)
		if id == "" || exists[strings.ToLower(id)] {
			continue
		}
		exists[strings.ToLower(id)] = true
		name := strings.TrimSpace(raw.Name)
		if name == "" {
			name = id
		}
		next.Models = append(next.Models, ModelEntry{
			ID:              id,
			Name:            name,
			ContextLength:   raw.ContextLength,
			MaxOutputTokens: raw.MaxOutputTokens,
			MinimumPlan:     raw.MinimumPlan,
			Source:          SourceRemoteGo,
			Enabled:         false, // 新加入的模型默认不放行，需用户在主列表手动开启。
		})
		added++
	}
	if added == 0 {
		return 0, nil
	}
	next.SchemaVersion = CurrentSchemaVersion
	next.UpdatedAt = time.Now()
	if err := m.saveLocked(next); err != nil {
		return 0, err
	}
	return added, nil
}

// Remove 从当前配置删除指定模型，并轮转双配置文件。
func (m *Manager) Remove(id string) error {
	removed, err := m.RemoveMany([]string{id})
	if err != nil {
		return err
	}
	if removed == 0 {
		return fmt.Errorf("未找到模型: %s", id)
	}
	return nil
}

// RemoveMany 批量从当前配置移除多款模型，仅轮转保存一次双配置文件。
func (m *Manager) RemoveMany(ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	targets := make(map[string]bool, len(ids))
	for _, id := range ids {
		if clean := strings.TrimSpace(id); clean != "" {
			targets[strings.ToLower(clean)] = true
		}
	}
	if len(targets) == 0 {
		return 0, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	next := m.cloneCfgLocked()
	filtered := make([]ModelEntry, 0, len(next.Models))
	removed := 0
	for _, item := range next.Models {
		if targets[strings.ToLower(item.ID)] {
			removed++
			continue
		}
		filtered = append(filtered, item)
	}
	if removed == 0 {
		return 0, nil
	}
	next.Models = filtered
	next.UpdatedAt = time.Now()
	if err := m.saveLocked(next); err != nil {
		return 0, err
	}
	return removed, nil
}

// LoadCachedCatalog 读取本地 models_cache.json；文件不存在时返回空缓存且不报错。
func (m *Manager) LoadCachedCatalog() (CatalogCache, error) {
	raw, err := os.ReadFile(m.CachePath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return CatalogCache{}, nil
		}
		return CatalogCache{}, fmt.Errorf("读取模型缓存失败: %w", err)
	}
	var cache CatalogCache
	if err := json.Unmarshal(raw, &cache); err != nil {
		return CatalogCache{}, fmt.Errorf("解析模型缓存失败: %w", err)
	}
	cache.Models = normalizeEntries(cache.Models)
	return cache, nil
}

type remoteCatalogWire struct {
	CatalogVersion string `json:"catalogVersion"`
	Data           []struct {
		ID              string `json:"id"`
		Name            string `json:"name"`
		Hidden          bool   `json:"hidden"`
		ContextLength   int    `json:"context_length"`
		MaxOutputTokens int    `json:"maxOutputTokens"`
		MinimumPlan     string `json:"minimumPlan"`
	} `json:"data"`
}

// RefreshCatalogCache 从 Command Code 官网拉取 Go 订阅可用模型并写入 models_cache.json（不修改主列表）。
func (m *Manager) RefreshCatalogCache(ctx context.Context) (CatalogCache, error) {
	wire, err := m.fetchRemoteCatalog(ctx)
	if err != nil {
		return CatalogCache{}, fmt.Errorf("从官网拉取模型列表失败: %w", err)
	}

	var goModels []ModelEntry
	seen := make(map[string]bool)
	for _, raw := range wire.Data {
		id := strings.TrimSpace(raw.ID)
		if raw.Hidden || id == "" || !isGoPlanEligible(raw.MinimumPlan) {
			continue
		}
		k := strings.ToLower(id)
		if seen[k] {
			continue
		}
		seen[k] = true
		name := strings.TrimSpace(raw.Name)
		if name == "" {
			name = id
		}
		goModels = append(goModels, ModelEntry{
			ID:              id,
			Name:            name,
			ContextLength:   raw.ContextLength,
			MaxOutputTokens: raw.MaxOutputTokens,
			MinimumPlan:     raw.MinimumPlan,
			Source:          SourceRemoteGo,
			Enabled:         false,
		})
	}
	if len(goModels) == 0 {
		return CatalogCache{}, errors.New("官网返回结果中没有 Go 订阅可用模型")
	}

	cache := CatalogCache{
		UpdatedAt:      time.Now(),
		CatalogVersion: wire.CatalogVersion,
		Models:         goModels,
	}
	raw, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return CatalogCache{}, err
	}
	if err := writeRawAtomic(m.dir, m.CachePath(), append(raw, '\n')); err != nil {
		return CatalogCache{}, err
	}
	return cache, nil
}

func (m *Manager) fetchRemoteCatalog(ctx context.Context) (remoteCatalogWire, error) {
	var out remoteCatalogWire
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, m.apiBaseURL+CatalogPath, nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "cli")

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return out, err
	}
	if resp.StatusCode >= 400 {
		return out, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, err
	}
	if len(out.Data) == 0 {
		return out, errors.New("模型列表为空")
	}
	return out, nil
}

func isGoPlanEligible(plan string) bool {
	p := strings.ToLower(strings.TrimSpace(plan))
	return p == "" || p == "individual-go" || p == "go"
}

func (m *Manager) cloneCfgLocked() ConfigFile {
	cp := ConfigFile{
		SchemaVersion: CurrentSchemaVersion,
		UpdatedAt:     m.cfg.UpdatedAt,
		Models:        make([]ModelEntry, len(m.cfg.Models)),
	}
	copy(cp.Models, m.cfg.Models)
	return cp
}

// saveLocked 先把现存 models_current.json 备份为 models_previous.json，再写入最新配置。
func (m *Manager) saveLocked(next ConfigFile) error {
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return err
	}
	if curBytes, err := os.ReadFile(m.CurrentPath()); err == nil && len(curBytes) > 0 {
		if err := writeRawAtomic(m.dir, m.PreviousPath(), curBytes); err != nil {
			return fmt.Errorf("轮转保存上一次配置失败: %w", err)
		}
	}
	if err := m.writeAtomic(m.CurrentPath(), next); err != nil {
		return err
	}
	m.cfg = next
	return nil
}

func (m *Manager) writeAtomic(target string, cfg ConfigFile) error {
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return writeRawAtomic(m.dir, target, append(raw, '\n'))
}

func writeRawAtomic(dir, target string, content []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(target)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func upgradeEntries(core, existing []ModelEntry, stripLegacyRemote bool) ([]ModelEntry, bool) {
	existingByID := make(map[string]ModelEntry, len(existing))
	for _, item := range existing {
		existingByID[strings.ToLower(item.ID)] = item
	}

	out := make([]ModelEntry, 0, len(core)+len(existing))
	seen := make(map[string]bool, len(core)+len(existing))

	for _, c := range core {
		k := strings.ToLower(c.ID)
		seen[k] = true
		entry := c
		if prev, ok := existingByID[k]; ok {
			entry.Enabled = prev.Enabled
			if prev.ContextLength > 0 && entry.ContextLength == 0 {
				entry.ContextLength = prev.ContextLength
			}
			if prev.MaxOutputTokens > 0 && entry.MaxOutputTokens == 0 {
				entry.MaxOutputTokens = prev.MaxOutputTokens
			}
		}
		out = append(out, entry)
	}

	if !stripLegacyRemote {
		for _, item := range existing {
			k := strings.ToLower(item.ID)
			if seen[k] {
				continue
			}
			seen[k] = true
			if item.Source == SourceHardcoded {
				item.Source = SourceRemoteGo
			}
			out = append(out, item)
		}
	}

	return out, !modelSlicesEqual(existing, out)
}

func modelSlicesEqual(a, b []ModelEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func normalizeEntries(in []ModelEntry) []ModelEntry {
	out := make([]ModelEntry, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, item := range in {
		id := strings.TrimSpace(item.ID)
		if id == "" || seen[strings.ToLower(id)] {
			continue
		}
		seen[strings.ToLower(id)] = true
		item.ID = id
		if item.Name == "" {
			item.Name = id
		}
		if item.Source == "" {
			item.Source = SourceRemoteGo
		}
		out = append(out, item)
	}
	return out
}

// HardcodedCoreModels 返回需求指定的三款硬编码核心模型（按 Command Code Go 官方精确 ID 配置）。
func HardcodedCoreModels() []ModelEntry {
	return []ModelEntry{
		{
			ID:            "deepseek/deepseek-v4.1-flash",
			Name:          "DeepSeek V4.1 Flash 1017",
			ContextLength: 1000000,
			MinimumPlan:   "individual-go",
			Source:        SourceHardcoded,
			Enabled:       true,
		},
		{
			ID:            "xiaomi/mimo-v2.6-flash",
			Name:          "MiMo V2.6 Flash",
			ContextLength: 1048576,
			MinimumPlan:   "individual-go",
			Source:        SourceHardcoded,
			Enabled:       true,
		},
		{
			ID:            "meta/muse-spark-1.3-contributor",
			Name:          "Muse Spark 1.3 Contributor",
			ContextLength: 1048576,
			MinimumPlan:   "individual-go",
			Source:        SourceHardcoded,
			Enabled:       true,
		},
	}
}
