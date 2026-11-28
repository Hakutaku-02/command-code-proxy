// Package accounts 实现与 cmdc-pak 0.8.5 完全兼容的 Command Code 加密账号池。
package accounts

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	accountsDirName = "commandcode_accounts"
	indexFileName   = "index.json"
	// 0.8.5 二进制中精确提取的 25 字节前缀（含末尾 \x00），切勿删改。
	keySaltPrefix = "cmdc-pak/gemini-token/v1\x00"
)

// ErrNoAccount 表示当前账号池中没有可用账号。
var ErrNoAccount = errors.New("未找到可用的 Command Code 账号")

// Account 对应单个加密账号文件及 index.json 中的条目结构。
type Account struct {
	UserID     string `json:"user_id"`
	UserName   string `json:"user_name"`
	Email      string `json:"email"`
	APIKey     string `json:"api_key"`
	BoundToken string `json:"bound_token,omitempty"`
	CreatedAt  int64  `json:"created_at"`
	LastUsed   int64  `json:"last_used"`
}

// Index 对应 index.json 解密后的顶层索引结构。
type Index struct {
	ActiveUserID string    `json:"active_user_id"`
	Accounts     []Account `json:"accounts"`
}

type encryptedEnvelope struct {
	V     int    `json:"v"`
	Nonce string `json:"nonce"`
	Data  string `json:"data"`
}

// Store 维护加密账号池的读写、切换与并发安全。
type Store struct {
	mu      sync.RWMutex
	dir     string
	key     [32]byte
	index   Index
	loaded  bool
	randSrc io.Reader
}

// NewStore 使用系统机器指纹初始化账号存储管理器。
func NewStore(configDir string) (*Store, error) {
	mid, err := MachineID()
	if err != nil {
		return nil, err
	}
	return NewStoreWithKey(configDir, DeriveKey(mid)), nil
}

// NewStoreWithKey 允许注入自定义密钥（便于单元测试验证兼容性）。
func NewStoreWithKey(configDir string, key [32]byte) *Store {
	return &Store{
		dir:     filepath.Join(configDir, accountsDirName),
		key:     key,
		randSrc: rand.Reader,
	}
}

// MachineID 复刻 0.8.5 的机器标识生成链：
// 优先执行 wmic csproduct get UUID（TrimSpace），失败回退至 hostname + "-" + username，
// 最后取 SHA-256 小写十六进制前 32 个字符。
func MachineID() (string, error) {
	raw := ""
	cmd := exec.Command("wmic", "csproduct", "get", "UUID")
	hideCommandWindow(cmd)
	if out, err := cmd.Output(); err == nil {
		raw = strings.TrimSpace(string(out))
	}
	if raw == "" {
		host, err := os.Hostname()
		if err != nil {
			host = ""
		}
		uname := ""
		if u, err := user.Current(); err == nil {
			uname = u.Username
		}
		if host == "" && uname == "" {
			return "", errors.New("无法获取主机名或当前用户名以生成机器标识")
		}
		raw = strings.TrimSpace(host + "-" + uname)
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])[:32], nil
}

// DeriveKey 根据 0.8.5 的 salt+mid 规则派生 32 字节 AES-256-GCM 密钥。
func DeriveKey(machineID string) [32]byte {
	return sha256.Sum256([]byte(keySaltPrefix + machineID))
}

// AccountFileName 返回单个账号对应的加密文件名（与 0.8.5 一致）。
func AccountFileName(userID string) string {
	sum := sha256.Sum256([]byte("cc_account:" + userID))
	return hex.EncodeToString(sum[:])[:16] + ".json"
}

// Load 从磁盘读取 index.json 与独立账号文件；若目录尚无数据则保持空集合。
func (s *Store) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	idxPath := filepath.Join(s.dir, indexFileName)
	var idx Index
	raw, err := os.ReadFile(idxPath)
	if err == nil {
		if err := s.decryptJSON(raw, &idx); err != nil {
			return fmt.Errorf("解密账号索引失败: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("读取账号索引失败: %w", err)
	}

	// 若存在单独账号文件但尚未收录进 index，一并加载并按 user_id 去重合并。
	byID := make(map[string]Account, len(idx.Accounts))
	for _, a := range idx.Accounts {
		if a.UserID != "" {
			byID[a.UserID] = a
		}
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || e.Name() == indexFileName || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.dir, e.Name()))
		if err != nil {
			continue
		}
		var a Account
		if err := s.decryptJSON(b, &a); err != nil || a.UserID == "" {
			continue
		}
		if existing, ok := byID[a.UserID]; !ok || a.LastUsed > existing.LastUsed || (a.APIKey != "" && existing.APIKey == "") {
			byID[a.UserID] = a
		}
	}

	merged := make([]Account, 0, len(byID))
	for _, a := range byID {
		merged = append(merged, a)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].CreatedAt != merged[j].CreatedAt {
			return merged[i].CreatedAt < merged[j].CreatedAt
		}
		return merged[i].UserID < merged[j].UserID
	})
	idx.Accounts = merged
	if idx.ActiveUserID == "" && len(merged) > 0 {
		idx.ActiveUserID = merged[0].UserID
	}
	if idx.ActiveUserID != "" {
		if _, ok := byID[idx.ActiveUserID]; !ok && len(merged) > 0 {
			idx.ActiveUserID = merged[0].UserID
		}
	}

	s.index = idx
	s.loaded = true
	return nil
}

// Snapshot 返回当前账号列表副本与激活账号 ID。
func (s *Store) Snapshot() (activeID string, list []Account) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	list = make([]Account, len(s.index.Accounts))
	copy(list, s.index.Accounts)
	return s.index.ActiveUserID, list
}

// Active 返回当前激活账号；若无激活账号但列表非空则回退至首个有效账号。
func (s *Store) Active() (Account, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.index.Accounts {
		if a.UserID == s.index.ActiveUserID && a.APIKey != "" {
			return a, nil
		}
	}
	for _, a := range s.index.Accounts {
		if a.APIKey != "" {
			return a, nil
		}
	}
	return Account{}, ErrNoAccount
}

// SetActive 将指定 userID 设为当前激活账号并落盘。
func (s *Store) SetActive(userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := false
	for _, a := range s.index.Accounts {
		if a.UserID == userID {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("账号 %s 不存在", userID)
	}
	s.index.ActiveUserID = userID
	return s.writeIndexLocked()
}

// Upsert 新增或更新账号，并可选自动设为激活账号。
func (s *Store) Upsert(acc Account, setActive bool) error {
	if acc.APIKey == "" {
		return errors.New("api_key 不能为空")
	}
	if acc.UserID == "" {
		sum := sha256.Sum256([]byte("manual:" + acc.APIKey))
		acc.UserID = "manual-" + hex.EncodeToString(sum[:8])
	}
	now := time.Now().Unix()
	acc.LastUsed = now

	s.mu.Lock()
	defer s.mu.Unlock()
	updated := false
	for i := range s.index.Accounts {
		if s.index.Accounts[i].UserID == acc.UserID {
			if acc.CreatedAt == 0 {
				acc.CreatedAt = s.index.Accounts[i].CreatedAt
			}
			if acc.CreatedAt == 0 {
				acc.CreatedAt = now
			}
			s.index.Accounts[i] = acc
			updated = true
			break
		}
	}
	if !updated {
		if acc.CreatedAt == 0 {
			acc.CreatedAt = now
		}
		s.index.Accounts = append(s.index.Accounts, acc)
	}
	if setActive || s.index.ActiveUserID == "" {
		s.index.ActiveUserID = acc.UserID
	}
	if err := s.writeAccountLocked(acc); err != nil {
		return err
	}
	return s.writeIndexLocked()
}

// TouchLastUsed 更新指定账号的最近使用时间戳。
func (s *Store) TouchLastUsed(userID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	for i := range s.index.Accounts {
		if s.index.Accounts[i].UserID == userID {
			s.index.Accounts[i].LastUsed = now
			_ = s.writeAccountLocked(s.index.Accounts[i])
			_ = s.writeIndexLocked()
			return
		}
	}
}

// Remove 从账号池删除账号及其独立的加密文件。
func (s *Store) Remove(userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make([]Account, 0, len(s.index.Accounts))
	found := false
	for _, a := range s.index.Accounts {
		if a.UserID == userID {
			found = true
			continue
		}
		next = append(next, a)
	}
	if !found {
		return nil
	}
	// 先删除加密账号文件，防止文件被占用删不掉时索引提前抹除、重启后 Load 合并孤儿文件复活账号。
	accPath := filepath.Join(s.dir, AccountFileName(userID))
	if err := os.Remove(accPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.index.Accounts = next
	if s.index.ActiveUserID == userID {
		if len(next) > 0 {
			s.index.ActiveUserID = next[0].UserID
		} else {
			s.index.ActiveUserID = ""
		}
	}
	return s.writeIndexLocked()
}

func (s *Store) writeAccountLocked(acc Account) error {
	return s.encryptAndWrite(filepath.Join(s.dir, AccountFileName(acc.UserID)), acc)
}

func (s *Store) writeIndexLocked() error {
	return s.encryptAndWrite(filepath.Join(s.dir, indexFileName), s.index)
}

func (s *Store) encryptAndWrite(target string, payload any) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	plain, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	blk, err := aes.NewCipher(s.key[:])
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(s.randSrc, nonce); err != nil {
		return err
	}
	ct := gcm.Seal(nil, nonce, plain, nil)
	env := encryptedEnvelope{
		V:     1,
		Nonce: base64.StdEncoding.EncodeToString(nonce),
		Data:  base64.StdEncoding.EncodeToString(ct),
	}
	out, err := json.Marshal(env)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".tmp-*")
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
	if _, err := tmp.Write(out); err != nil {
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

func (s *Store) decryptJSON(raw []byte, dst any) error {
	var env encryptedEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	if env.V != 1 || env.Nonce == "" || env.Data == "" {
		return errors.New("无效的加密信封格式")
	}
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil {
		return err
	}
	data, err := base64.StdEncoding.DecodeString(env.Data)
	if err != nil {
		return err
	}
	blk, err := aes.NewCipher(s.key[:])
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return err
	}
	if len(nonce) != gcm.NonceSize() {
		return fmt.Errorf("nonce 长度异常: %d", len(nonce))
	}
	plain, err := gcm.Open(nil, nonce, data, nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(plain, dst)
}
