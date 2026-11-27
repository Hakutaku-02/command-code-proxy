// Package models 管理 Command Code 可用模型列表、官网 Go 订阅同步与双配置文件轮转。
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
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	CurrentFileName  = "models_current.json"
	PreviousFileName = "models_previous.json"
	CatalogPath      = "/provider/v1/models?view=client"

	SourceHardcoded = "hardcoded"
	SourceRemoteGo  = "remote-go"
	SourceManual    = "manual"
)

// ModelEntry 描述一条网关模型白名单配置。
type ModelEntry struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Aliases         []string `json:"aliases,omitempty"`
	ContextLength   int      `json:"context_length,omitempty"`
	MaxOutputTokens int      `json:"max_output_tokens,omitempty"`
	MinimumPlan     string   `json:"minimum_plan,omitempty"`
	Source          string   `json:"source"`
	Enabled         bool     `json:"enabled"`
}

// ConfigFile 对应落盘到 models_current.json 与 models_previous.json 的完整结构。
type ConfigFile struct {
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

// Manager 负责线程安全地加载、轮转双配置文件、同步官网模型列表与校验放行。
type Manager struct {
	mu         sync.RWMutex
	dir        string
	httpClient *http.Client
	apiBaseURL string
	cfg        ConfigFile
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

// Load 读取 models_current.json；若不存在则用硬编码核心模型 + 内置 Go 列表初始化。
func (m *Manager) Load() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	raw, err := os.ReadFile(m.CurrentPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			initCfg := ConfigFile{
				UpdatedAt:      time.Now(),
				CatalogVersion: "builtin-go-v1",
				Models:         initialMergedModels(),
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
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return fmt.Errorf("解析 %s 失败: %w", CurrentFileName, err)
	}
	cfg.Models = normalizeEntries(cfg.Models)
	m.cfg = cfg
	return nil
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
	prev.Models = normalizeEntries(prev.Models)
	prev.UpdatedAt = time.Now()
	return m.saveLocked(prev)
}

// Snapshot 返回当前内存配置的只读副本。
func (m *Manager) Snapshot() ConfigFile {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := ConfigFile{
		UpdatedAt:      m.cfg.UpdatedAt,
		CatalogVersion: m.cfg.CatalogVersion,
		Models:         make([]ModelEntry, len(m.cfg.Models)),
	}
	for i, item := range m.cfg.Models {
		cp := item
		cp.Aliases = append([]string(nil), item.Aliases...)
		out.Models[i] = cp
	}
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

// ResolveAllowed 校验请求模型是否处于当前放行列表（按 ID 或 Aliases 大小写不敏感匹配），
// 命中后返回上游规范化 ID。
func (m *Manager) ResolveAllowed(requested string) (string, bool) {
	req := strings.TrimSpace(requested)
	if req == "" {
		return "", false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	// 先做精确区分大小写匹配，再回退大小写不敏感匹配。
	for _, item := range m.cfg.Models {
		if !item.Enabled {
			continue
		}
		if item.ID == req {
			return item.ID, true
		}
		for _, a := range item.Aliases {
			if a == req {
				return item.ID, true
			}
		}
	}
	for _, item := range m.cfg.Models {
		if !item.Enabled {
			continue
		}
		if strings.EqualFold(item.ID, req) {
			return item.ID, true
		}
		for _, a := range item.Aliases {
			if strings.EqualFold(a, req) {
				return item.ID, true
			}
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
	m.mu.Lock()
	defer m.mu.Unlock()
	next := m.cloneCfgLocked()
	found := false
	for i := range next.Models {
		if strings.EqualFold(next.Models[i].ID, id) {
			next.Models[i].Enabled = enabled
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("未找到模型: %s", id)
	}
	next.UpdatedAt = time.Now()
	return m.saveLocked(next)
}

// SetAllEnabled 批量放行全部模型，或仅放行硬编码核心三款模型。
func (m *Manager) SetAllEnabled(onlyCore bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := m.cloneCfgLocked()
	coreSet := make(map[string]bool)
	for _, c := range HardcodedCoreModels() {
		coreSet[strings.ToLower(c.ID)] = true
	}
	for i := range next.Models {
		if onlyCore {
			next.Models[i].Enabled = coreSet[strings.ToLower(next.Models[i].ID)]
		} else {
			next.Models[i].Enabled = true
		}
	}
	next.UpdatedAt = time.Now()
	return m.saveLocked(next)
}

// AddManual 手动新增或更新一条模型配置（默认启用放行），并轮转双配置文件。
func (m *Manager) AddManual(id, name string, aliases []string) error {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return errors.New("模型 ID 不能为空")
	}
	cleanName := strings.TrimSpace(name)
	if cleanName == "" {
		cleanName = cleanID
	}
	entry := ModelEntry{
		ID:          cleanID,
		Name:        cleanName,
		Aliases:     buildAliases(cleanID, aliases),
		MinimumPlan: "manual",
		Source:      SourceManual,
		Enabled:     true,
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	next := m.cloneCfgLocked()
	updated := false
	for i := range next.Models {
		if strings.EqualFold(next.Models[i].ID, cleanID) {
			next.Models[i].Name = entry.Name
			next.Models[i].Aliases = mergeStrings(next.Models[i].Aliases, entry.Aliases)
			next.Models[i].Enabled = true
			if next.Models[i].Source != SourceHardcoded {
				next.Models[i].Source = SourceManual
			}
			updated = true
			break
		}
	}
	if !updated {
		next.Models = append([]ModelEntry{entry}, next.Models...)
	}
	next.UpdatedAt = time.Now()
	return m.saveLocked(next)
}

// Remove 从当前配置删除指定模型，并轮转双配置文件。
func (m *Manager) Remove(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := m.cloneCfgLocked()
	filtered := make([]ModelEntry, 0, len(next.Models))
	removed := false
	for _, item := range next.Models {
		if strings.EqualFold(item.ID, id) {
			removed = true
			continue
		}
		filtered = append(filtered, item)
	}
	if !removed {
		return fmt.Errorf("未找到模型: %s", id)
	}
	next.Models = filtered
	next.UpdatedAt = time.Now()
	return m.saveLocked(next)
}

type remoteCatalogWire struct {
	CatalogVersion string `json:"catalogVersion"`
	Data           []struct {
		ID              string   `json:"id"`
		Name            string   `json:"name"`
		Aliases         []string `json:"aliases"`
		Hidden          bool     `json:"hidden"`
		ContextLength   int      `json:"context_length"`
		MaxOutputTokens int      `json:"maxOutputTokens"`
		MinimumPlan     string   `json:"minimumPlan"`
	} `json:"data"`
}

// SyncRemote 从 Command Code 官网拉取最新 Go 订阅可用模型，失败时尝试读取本机 CLI 缓存；
// 返回本次拉取到的 Go 可用模型总数，并与硬编码核心模型合并写入双配置文件。
func (m *Manager) SyncRemote(ctx context.Context) (int, error) {
	wire, err := m.fetchRemoteCatalog(ctx)
	if err != nil {
		localWire, localErr := readLocalCLICache()
		if localErr != nil {
			return 0, fmt.Errorf("从官网拉取模型失败且无本地 CLI 缓存: %w", err)
		}
		wire = localWire
	}

	var goModels []ModelEntry
	for _, raw := range wire.Data {
		if raw.Hidden || strings.TrimSpace(raw.ID) == "" {
			continue
		}
		if !isGoPlanEligible(raw.MinimumPlan) {
			continue
		}
		goModels = append(goModels, ModelEntry{
			ID:              strings.TrimSpace(raw.ID),
			Name:            strings.TrimSpace(raw.Name),
			Aliases:         buildAliases(raw.ID, raw.Aliases),
			ContextLength:   raw.ContextLength,
			MaxOutputTokens: raw.MaxOutputTokens,
			MinimumPlan:     raw.MinimumPlan,
			Source:          SourceRemoteGo,
			Enabled:         true,
		})
	}
	if len(goModels) == 0 {
		return 0, errors.New("官网返回结果中没有 Go 订阅可用模型")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	merged := mergeWithCoreAndExisting(HardcodedCoreModels(), goModels, m.cfg.Models)
	next := ConfigFile{
		UpdatedAt:      time.Now(),
		CatalogVersion: wire.CatalogVersion,
		Models:         merged,
	}
	if err := m.saveLocked(next); err != nil {
		return 0, err
	}
	return len(goModels), nil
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

func readLocalCLICache() (remoteCatalogWire, error) {
	var out remoteCatalogWire
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return out, errors.New("无法定位用户目录")
	}
	pattern := filepath.Join(home, ".commandcode", "cache", "model-catalog", "v1", "catalog-*.json")
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return out, errors.New("未发现本地 CLI 缓存")
	}
	sort.Strings(matches)
	raw, err := os.ReadFile(matches[len(matches)-1])
	if err != nil {
		return out, err
	}
	var cacheEnvelope struct {
		Body remoteCatalogWire `json:"body"`
	}
	if err := json.Unmarshal(raw, &cacheEnvelope); err != nil {
		return out, err
	}
	if len(cacheEnvelope.Body.Data) == 0 {
		return out, errors.New("缓存数据为空")
	}
	return cacheEnvelope.Body, nil
}

func isGoPlanEligible(plan string) bool {
	p := strings.ToLower(strings.TrimSpace(plan))
	return p == "" || p == "individual-go" || p == "go"
}

func (m *Manager) cloneCfgLocked() ConfigFile {
	cp := ConfigFile{
		UpdatedAt:      m.cfg.UpdatedAt,
		CatalogVersion: m.cfg.CatalogVersion,
		Models:         make([]ModelEntry, len(m.cfg.Models)),
	}
	for i, item := range m.cfg.Models {
		cp.Models[i] = item
		cp.Models[i].Aliases = append([]string(nil), item.Aliases...)
	}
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

func initialMergedModels() []ModelEntry {
	return mergeWithCoreAndExisting(HardcodedCoreModels(), BuiltinGoFallbackModels(), nil)
}

func mergeWithCoreAndExisting(core, remote, existing []ModelEntry) []ModelEntry {
	existingByID := make(map[string]ModelEntry, len(existing))
	for _, item := range existing {
		existingByID[strings.ToLower(item.ID)] = item
	}

	seen := make(map[string]bool)
	out := make([]ModelEntry, 0, len(core)+len(remote)+len(existing))

	appendEntry := func(e ModelEntry, preserveToggle bool) {
		k := strings.ToLower(e.ID)
		if seen[k] {
			return
		}
		seen[k] = true
		e.Aliases = buildAliases(e.ID, e.Aliases)
		if prev, ok := existingByID[k]; ok {
			if preserveToggle {
				e.Enabled = prev.Enabled
			}
			e.Aliases = mergeStrings(e.Aliases, prev.Aliases)
		}
		out = append(out, e)
	}

	// 1. 优先置顶硬编码核心模型（并合并远程获取到的上下文窗口信息）。
	remoteByID := make(map[string]ModelEntry, len(remote))
	for _, r := range remote {
		remoteByID[strings.ToLower(r.ID)] = r
	}
	for _, c := range core {
		if r, ok := remoteByID[strings.ToLower(c.ID)]; ok {
			if r.ContextLength > 0 {
				c.ContextLength = r.ContextLength
			}
			c.Aliases = mergeStrings(c.Aliases, r.Aliases)
		}
		appendEntry(c, true)
	}

	// 2. 合入从官网/内置 Go 清单拉取的其他 Go 订阅可用模型。
	for _, r := range remote {
		appendEntry(r, true)
	}

	// 3. 保留用户手动添加的模型条目。
	for _, item := range existing {
		if item.Source == SourceManual {
			appendEntry(item, false)
		}
	}
	return out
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
		item.Aliases = buildAliases(id, item.Aliases)
		if item.Source == "" {
			item.Source = SourceRemoteGo
		}
		out = append(out, item)
	}
	return out
}

func buildAliases(id string, extra []string) []string {
	var list []string
	if idx := strings.IndexByte(id, '/'); idx >= 0 && idx+1 < len(id) {
		short := id[idx+1:]
		list = append(list, short)
		if lower := strings.ToLower(short); lower != short {
			list = append(list, lower)
		}
	}
	return mergeStrings(list, extra)
}

func mergeStrings(a, b []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[strings.ToLower(s)] {
			return
		}
		seen[strings.ToLower(s)] = true
		out = append(out, s)
	}
	for _, x := range a {
		add(x)
	}
	for _, x := range b {
		add(x)
	}
	return out
}

// HardcodedCoreModels 返回需求指定的硬编码核心模型（按 Command Code Go 官方精确 ID 配置）。
func HardcodedCoreModels() []ModelEntry {
	return []ModelEntry{
		{
			ID:            "deepseek/deepseek-v4.1-flash",
			Name:          "DeepSeek V4.1 Flash (latest)",
			Aliases:       []string{"deepseek-v4.1-flash"},
			ContextLength: 1000000,
			MinimumPlan:   "individual-go",
			Source:        SourceHardcoded,
			Enabled:       true,
		},
		{
			ID:            "xiaomi/mimo-v2.6-pro",
			Name:          "MiMo V2.6 Pro",
			Aliases:       []string{"mimo-v2.6-pro", "mimo-v2.6", "xiaomi/mimo-v2.6"},
			ContextLength: 1048576,
			MinimumPlan:   "individual-go",
			Source:        SourceHardcoded,
			Enabled:       true,
		},
		{
			ID:            "xiaomi/mimo-v2.6-flash",
			Name:          "MiMo V2.6 Flash",
			Aliases:       []string{"mimo-v2.6-flash"},
			ContextLength: 1048576,
			MinimumPlan:   "individual-go",
			Source:        SourceHardcoded,
			Enabled:       true,
		},
		{
			ID:            "meta/muse-spark-1.3-contributor",
			Name:          "Muse Spark 1.3 Contributor",
			Aliases:       []string{"muse-spark-1.3-contributor"},
			ContextLength: 1048576,
			MinimumPlan:   "individual-go",
			Source:        SourceHardcoded,
			Enabled:       true,
		},
	}
}

// BuiltinGoFallbackModels 提供从官方 command-code CLI 提取的 Go 订阅模型离线初始清单。
func BuiltinGoFallbackModels() []ModelEntry {
	specs := []struct {
		id     string
		name   string
		ctx    int
		maxOut int
		alias  []string
	}{
		{"gpt-6-luna", "GPT-6 Luna", 1050000, 0, nil},
		{"gpt-5.6-luna", "GPT-5.6 Luna", 1050000, 0, nil},
		{"deepseek/deepseek-v4-pro", "DeepSeek V4 Pro (latest)", 1000000, 0, nil},
		{"deepseek/deepseek-v4-flash", "DeepSeek V4 Flash (latest)", 1000000, 0, nil},
		{"deepseek/deepseek-v4-flash-vision-exp", "DeepSeek V4 Flash Vision (exp)", 1000000, 0, nil},
		{"deepseek/deepseek-v4-flash-fast", "DeepSeek V4 Flash Fast", 1000000, 0, nil},
		{"deepseek/deepseek-v4.1-flash-fast", "DeepSeek V4.1 Flash Fast (latest)", 1000000, 0, nil},
		{"moonshotai/Kimi-K3.1-Pro", "Kimi K3.1 Pro", 1048576, 0, nil},
		{"moonshotai/Kimi-K3", "Kimi K3", 1000000, 0, nil},
		{"moonshotai/Kimi-K2.7-Code", "Kimi K2.7 Code", 256000, 0, nil},
		{"moonshotai/Kimi-K2.7-Code-Highspeed", "Kimi K2.7 Code HighSpeed", 262000, 0, nil},
		{"moonshotai/Kimi-K2.6", "Kimi K2.6", 256000, 0, nil},
		{"moonshotai/Kimi-K2.5", "Kimi K2.5", 256000, 0, nil},
		{"z-ai/glm-5.3-flash", "GLM-5.3 Flash", 1048576, 131072, nil},
		{"z-ai/glm-5.3-flashx", "GLM-5.3 FlashX", 1000000, 131072, nil},
		{"zai-org/GLM-5.3", "GLM-5.3", 1000000, 0, nil},
		{"zai-org/GLM-5.2", "GLM-5.2", 1000000, 0, nil},
		{"zai-org/GLM-5.2-Fast", "GLM-5.2 Fast", 1000000, 0, nil},
		{"zai-org/GLM-5.1", "GLM-5.1", 200000, 0, nil},
		{"zai-org/GLM-5", "GLM-5", 200000, 0, nil},
		{"minimax/minimax-m3.1-flash", "MiniMax M3.1 Flash", 1000000, 0, []string{"minimax/minimax-m3.1-flash-preview"}},
		{"MiniMaxAI/MiniMax-M3", "MiniMax M3", 1000000, 0, nil},
		{"MiniMaxAI/MiniMax-M2.7", "MiniMax M2.7", 200000, 0, nil},
		{"MiniMaxAI/MiniMax-M2.5", "MiniMax M2.5", 200000, 0, nil},
		{"ornith/ornith-1.5-122b", "Ornith 1.5 122B", 262144, 0, nil},
		{"Qwen/Qwen4-Max", "Qwen 4 Max", 1000000, 0, nil},
		{"Qwen/Qwen3.8-Omni-Flash", "Qwen 3.8 Omni Flash", 1000000, 131072, nil},
		{"Qwen/Qwen3.8-Max-0902", "Qwen 3.8 Max 0902", 1000000, 0, nil},
		{"Qwen/Qwen3.8-Max", "Qwen 3.8 Max", 1000000, 0, nil},
		{"Qwen/Qwen3.8-27B", "Qwen 3.8 27B", 262144, 32768, nil},
		{"Qwen/Qwen3.8-Flash", "Qwen 3.8 Flash", 1000000, 0, nil},
		{"Qwen/Qwen3.7-Max", "Qwen 3.7 Max", 1000000, 0, nil},
		{"Qwen/Qwen3.7-Plus", "Qwen 3.7 Plus", 1000000, 0, nil},
		{"Qwen/Qwen3.7-Flash", "Qwen 3.7 Flash", 1000000, 0, nil},
		{"Qwen/Qwen3.6-Max-Preview", "Qwen 3.6 Max Preview", 200000, 0, nil},
		{"Qwen/Qwen3.6-Plus", "Qwen 3.6 Plus", 200000, 0, nil},
		{"meituan/LongCat-2.0", "LongCat 2.0", 1048576, 0, nil},
		{"stepfun/Step-5-Preview", "Step 5 Preview", 1000000, 0, nil},
		{"stepfun/Step-3.7-Flash", "Step 3.7 Flash", 256000, 0, nil},
		{"stepfun/Step-3.5-Flash", "Step 3.5 Flash", 262144, 0, nil},
		{"tencent/hy3-paid", "Tencent Hy3", 262144, 0, nil},
		{"tencent/hy4", "Tencent Hy4", 1024000, 0, nil},
		{"tencent/hy4-flash", "Tencent Hy4 Flash", 1024000, 0, nil},
		{"tencent/hy4-preview", "Tencent Hy4 Preview", 1048576, 0, nil},
		{"nvidia/nemotron-3-ultra-550b-a55b", "Nemotron 3 Ultra", 1000000, 0, nil},
		{"nvidia/nemotron-3.5-super-vl", "Nemotron 3.5 Super VL", 262144, 0, nil},
		{"thinkingmachines/inkling", "Inkling", 256000, 0, nil},
		{"thinkingmachines/inkling-small", "Inkling Small", 1000000, 0, nil},
		{"thinkingmachines/inkling-2-mini", "Inkling 2 Mini", 1048576, 0, nil},
		{"recursive/flint-v1.0:free", "Flint", 262144, 0, nil},
		{"stealth/glyph-cluster:free", "Glyph Cluster", 256000, 256000, nil},
		{"inclusionai/ling-3.1-flash", "Ling 3.1 Flash", 262144, 32768, nil},
		{"inclusionai/ling-3.1-flash-1019", "Ling 3.1 Flash 1019", 1000000, 262144, nil},
		{"meta/muse-spark-1.2-contributor", "Muse Spark 1.2 Contributor", 1048576, 0, nil},
		{"meta/muse-spark-open", "Muse Spark Open", 1048576, 0, nil},
		{"meta/muse-ember", "Muse Ember", 1048576, 0, nil},
		{"xai/grok-4.5", "Grok 4.5", 500000, 0, nil},
		{"mistral/mistral-large-4", "Mistral Large 4", 524288, 262144, nil},
	}

	out := make([]ModelEntry, 0, len(specs))
	for _, s := range specs {
		out = append(out, ModelEntry{
			ID:              s.id,
			Name:            s.name,
			Aliases:         buildAliases(s.id, s.alias),
			ContextLength:   s.ctx,
			MaxOutputTokens: s.maxOut,
			MinimumPlan:     "individual-go",
			Source:          SourceRemoteGo,
			Enabled:         true,
		})
	}
	return out
}
