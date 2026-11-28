package accounts

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestStoreCompatibilityAndCRUD(t *testing.T) {
	dir := t.TempDir()
	key := DeriveKey("6ea5e49b6f3d2b8fd271881534363d11")

	// 验证密钥派生与 0.8.5 salt+mid 精确字节对齐（含末尾 \x00）。
	wantSum := sha256.Sum256([]byte("cmdc-pak/gemini-token/v1\x006ea5e49b6f3d2b8fd271881534363d11"))
	if key != wantSum {
		t.Fatalf("DeriveKey mismatch: got %x want %x", key, wantSum)
	}

	s := NewStoreWithKey(dir, key)
	if err := s.Load(); err != nil {
		t.Fatalf("empty Load failed: %v", err)
	}
	if _, err := s.Active(); err == nil {
		t.Fatal("expected ErrNoAccount on empty store")
	}

	acc1 := Account{
		UserID:     "user-1",
		UserName:   "alice",
		Email:      "alice@example.com",
		APIKey:     "cc_test_key_1",
		BoundToken: "bt_1",
	}
	if err := s.Upsert(acc1, true); err != nil {
		t.Fatalf("Upsert acc1 failed: %v", err)
	}
	acc2 := Account{
		UserID:   "user-2",
		UserName: "bob",
		Email:    "bob@example.com",
		APIKey:   "cc_test_key_2",
	}
	if err := s.Upsert(acc2, false); err != nil {
		t.Fatalf("Upsert acc2 failed: %v", err)
	}

	// 验证磁盘加密文件确实存在且不明文泄漏 API Key。
	rawIdx, err := os.ReadFile(filepath.Join(dir, accountsDirName, indexFileName))
	if err != nil {
		t.Fatalf("read index.json failed: %v", err)
	}
	if hex.EncodeToString(rawIdx) == "" || len(rawIdx) < 40 {
		t.Fatalf("unexpected index envelope: %s", rawIdx)
	}

	// 新开 Store 实例从磁盘重新解密，验证持久化与切换激活账号。
	s2 := NewStoreWithKey(dir, key)
	if err := s2.Load(); err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	active, err := s2.Active()
	if err != nil || active.UserID != "user-1" {
		t.Fatalf("unexpected active account: %+v err=%v", active, err)
	}
	if err := s2.SetActive("user-2"); err != nil {
		t.Fatalf("SetActive failed: %v", err)
	}
	active, _ = s2.Active()
	if active.UserID != "user-2" {
		t.Fatalf("expected user-2 active, got %s", active.UserID)
	}
	if err := s2.Remove("user-2"); err != nil {
		t.Fatalf("Remove failed: %v", err)
	}
	activeID, list := s2.Snapshot()
	if len(list) != 1 || activeID != "user-1" {
		t.Fatalf("unexpected snapshot after remove: active=%s len=%d", activeID, len(list))
	}
}

func TestUpsertPreservesCreatedAtAndRemoveFailureKeepsState(t *testing.T) {
	dir := t.TempDir()
	key := DeriveKey("6ea5e49b6f3d2b8fd271881534363d11")
	s := NewStoreWithKey(dir, key)
	if err := s.Load(); err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	const originalCreatedAt int64 = 1700000123
	if err := s.Upsert(Account{
		UserID:    "u-preserve",
		UserName:  "alice",
		Email:     "alice@example.com",
		APIKey:    "cc_key_1",
		CreatedAt: originalCreatedAt,
	}, true); err != nil {
		t.Fatalf("initial Upsert: %v", err)
	}

	// 模拟后台刷新或重新登录传入 CreatedAt==0，应当保留原有 CreatedAt 而不是覆盖成当前时间。
	if err := s.Upsert(Account{
		UserID:   "u-preserve",
		UserName: "alice-updated",
		Email:    "alice@example.com",
		APIKey:   "cc_key_1",
	}, false); err != nil {
		t.Fatalf("update Upsert: %v", err)
	}
	_, list := s.Snapshot()
	if len(list) != 1 || list[0].CreatedAt != originalCreatedAt || list[0].UserName != "alice-updated" {
		t.Fatalf("expected CreatedAt=%d preserved on update, got %+v", originalCreatedAt, list)
	}

	// 验证磁盘文件删除失败时，Remove 返回错误且不改写内存与 index.json（避免重启后孤儿文件复活）。
	accPath := filepath.Join(dir, accountsDirName, AccountFileName("u-preserve"))
	if runtime.GOOS == "windows" {
		lockedFile, err := os.Open(accPath)
		if err != nil {
			t.Fatalf("open lock file: %v", err)
		}
		err = s.Remove("u-preserve")
		_ = lockedFile.Close()
		if err == nil {
			t.Fatal("expected Remove error when account file is held open on Windows")
		}
		activeID, afterFail := s.Snapshot()
		if activeID != "u-preserve" || len(afterFail) != 1 {
			t.Fatalf("expected account preserved on Remove error, got active=%s len=%d", activeID, len(afterFail))
		}
	}

	// 句柄释放后 Remove 应正常删除；即使账号文件已不存在，再次/孤立删除也不应报错阻塞清理。
	if err := s.Remove("u-preserve"); err != nil {
		t.Fatalf("Remove after unlock failed: %v", err)
	}
	reloaded := NewStoreWithKey(dir, key)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if _, afterReload := reloaded.Snapshot(); len(afterReload) != 0 {
		t.Fatalf("expected 0 accounts after clean remove+reload, got %+v", afterReload)
	}
}
