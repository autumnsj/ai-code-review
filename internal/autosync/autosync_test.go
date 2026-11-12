package autosync

import (
	"context"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/ai-code-review/aicr/internal/domain"
	"github.com/ai-code-review/aicr/internal/store"
)

func TestAutoSyncCreds(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")
	db, err := store.Open(store.DriverSQLite, dbPath, nil)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	st := store.New(db, store.DriverSQLite)
	ctx := context.Background()

	// 1. 创建 HTTPS Token 凭据（默认开启 auto_sync）
	c1, err := st.CreateCredential(ctx, store.CreateCredentialInput{
		Name:       "my-gitea",
		Type:       domain.CredentialHTTPSToken,
		Secret:     "secret-token-123",
		Provider:   "gitea",
		APIBaseURL: "http://gitea.local:3000",
		AutoSync:   true,
	})
	if err != nil {
		t.Fatalf("create cred1: %v", err)
	}
	if !c1.AutoSync {
		t.Fatalf("expected auto_sync=true")
	}

	// 2. 创建 SSH 凭据（不应参与 auto_sync）
	_, err = st.CreateCredential(ctx, store.CreateCredentialInput{
		Name:     "my-ssh",
		Type:     domain.CredentialSSH,
		Secret:   "ssh-key-pem",
		AutoSync: false,
	})
	if err != nil {
		t.Fatalf("create cred2: %v", err)
	}

	// 3. 创建关闭了 auto_sync 的 HTTPS 凭据
	_, err = st.CreateCredential(ctx, store.CreateCredentialInput{
		Name:     "my-github-disabled",
		Type:     domain.CredentialHTTPSToken,
		Secret:   "ghp_xyz",
		Provider: "github",
		AutoSync: false,
	})
	if err != nil {
		t.Fatalf("create cred3: %v", err)
	}

	// 4. 查询 ListAutoSyncCredentials，应只包含 my-gitea
	autoCreds, err := st.ListAutoSyncCredentials(ctx)
	if err != nil {
		t.Fatalf("list auto sync creds: %v", err)
	}
	if len(autoCreds) != 1 {
		t.Fatalf("expected 1 auto sync cred, got %d", len(autoCreds))
	}
	if autoCreds[0].Name != "my-gitea" {
		t.Fatalf("expected 'my-gitea', got %s", autoCreds[0].Name)
	}

	// 5. 更新同步状态
	statusMsg := "成功发现 5 个仓库，新增 5 个"
	if err := st.UpdateCredentialSyncResult(ctx, c1.ID, statusMsg); err != nil {
		t.Fatalf("update sync result: %v", err)
	}

	updatedC1, err := st.GetCredential(ctx, c1.ID)
	if err != nil {
		t.Fatalf("get credential: %v", err)
	}
	if updatedC1.SyncStatus != statusMsg {
		t.Fatalf("expected status %q, got %q", statusMsg, updatedC1.SyncStatus)
	}
	if updatedC1.LastSyncAt == nil {
		t.Fatalf("expected last_sync_at to be populated")
	}

	// 6. 测试 Service 结构体构造
	svc := NewService(st, zap.NewNop(), "http://localhost:8080")
	if svc == nil {
		t.Fatal("expected non-nil service")
	}
}
