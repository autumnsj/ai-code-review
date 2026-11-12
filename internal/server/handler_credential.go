package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/ai-code-review/aicr/internal/domain"
	"github.com/ai-code-review/aicr/internal/sshkey"
	"github.com/ai-code-review/aicr/internal/store"
)

type credentialResp struct {
	ID           int64   `json:"id"`
	Name         string  `json:"name"`
	Type         string  `json:"type"`
	PublicKey    string  `json:"public_key,omitempty"`
	Fingerprint  string  `json:"fingerprint,omitempty"`
	Provider     string  `json:"provider,omitempty"`
	APIBaseURL   string  `json:"api_base_url,omitempty"`
	AutoSync     bool    `json:"auto_sync"`
	LastSyncAt   *string `json:"last_sync_at,omitempty"`
	SyncStatus   string  `json:"sync_status,omitempty"`
	SecretSet    bool    `json:"secret_set"`
	SecretMasked string  `json:"secret_masked,omitempty"`
	CreatedAt    string  `json:"created_at"`
}

type credentialWithKeyResp struct {
	credentialResp
	// PrivateKey 仅在创建自动生成的 SSH 密钥时一次性返回，之后不再提供。
	PrivateKey string `json:"private_key,omitempty"`
}

func (s *Server) toCredentialResp(c *domain.Credential) credentialResp {
	resp := credentialResp{
		ID:          c.ID,
		Name:        c.Name,
		Type:        c.Type,
		PublicKey:   c.PublicKey,
		Fingerprint: c.Fingerprint,
		Provider:    c.Provider,
		APIBaseURL:  c.APIBaseURL,
		AutoSync:    c.AutoSync,
		SyncStatus:  c.SyncStatus,
		CreatedAt:   c.CreatedAt.Format("2006-01-02 15:04"),
	}
	if c.LastSyncAt != nil {
		t := c.LastSyncAt.Format("2006-01-02 15:04:05")
		resp.LastSyncAt = &t
	}
	if c.Type == domain.CredentialHTTPSToken {
		resp.SecretSet = c.Secret != ""
		resp.SecretMasked = maskKey(c.Secret)
	} else {
		resp.SecretSet = c.Secret != ""
	}
	return resp
}

type createCredentialReq struct {
	Name       string `json:"name" binding:"required"`
	Type       string `json:"type" binding:"required"`
	Secret     string `json:"secret"` // 粘贴的 SSH 私钥，或 HTTPS token
	Provider   string `json:"provider"`
	APIBaseURL string `json:"api_base_url"`
	AutoSync   *bool  `json:"auto_sync"`
}

// POST /api/admin/credentials
func (s *Server) createCredential(c *gin.Context) {
	var req createCredentialReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "名称不能为空"})
		return
	}

	in := store.CreateCredentialInput{Name: req.Name}
	var oneTimePrivateKey string

	switch req.Type {
	case domain.CredentialSSH:
		if strings.TrimSpace(req.Secret) != "" {
			// 粘贴已有私钥：校验并派生公钥/指纹
			kp, err := sshkey.ParsePrivateKey([]byte(req.Secret))
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			in.Secret = kp.PrivatePEM
			in.PublicKey = kp.Public
			in.Fingerprint = kp.Fingerprint
		} else {
			// 自动生成新密钥对
			kp, err := sshkey.GenerateEd25519()
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "生成密钥失败: " + err.Error()})
				return
			}
			in.Secret = kp.PrivatePEM
			in.PublicKey = kp.Public
			in.Fingerprint = kp.Fingerprint
			oneTimePrivateKey = kp.PrivatePEM
		}
		in.Type = domain.CredentialSSH
	case domain.CredentialHTTPSToken:
		if strings.TrimSpace(req.Secret) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "HTTPS Token 不能为空"})
			return
		}
		in.Type = domain.CredentialHTTPSToken
		in.Secret = req.Secret
		in.Provider = strings.TrimSpace(req.Provider)
		in.APIBaseURL = strings.TrimSpace(req.APIBaseURL)
		autoSync := true
		if req.AutoSync != nil {
			autoSync = *req.AutoSync
		}
		in.AutoSync = autoSync
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "type 必须为 ssh 或 https_token"})
		return
	}

	cred, err := s.store.CreateCredential(c.Request.Context(), in)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// 开启了自动同步的 HTTPS Token 凭据，在保存后异步触发首次仓库发现与监控接入
	if cred.Type == domain.CredentialHTTPSToken && cred.AutoSync {
		go func(credID int64) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			if _, err := s.syncer.SyncCredential(ctx, credID, false); err != nil {
				s.log.Warn("凭据创建后自动发现仓库失败", zap.Int64("cred_id", credID), zap.Error(err))
			}
		}(cred.ID)
	}

	resp := credentialWithKeyResp{credentialResp: s.toCredentialResp(cred), PrivateKey: oneTimePrivateKey}
	c.JSON(http.StatusCreated, resp)
}

// GET /api/admin/credentials
func (s *Server) listCredentials(c *gin.Context) {
	creds, err := s.store.ListCredentials(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	out := make([]credentialResp, 0, len(creds))
	for _, cred := range creds {
		out = append(out, s.toCredentialResp(cred))
	}
	c.JSON(http.StatusOK, gin.H{"items": out})
}

type updateCredentialReq struct {
	Name       *string `json:"name"`
	Secret     *string `json:"secret"`
	Provider   *string `json:"provider"`
	APIBaseURL *string `json:"api_base_url"`
	AutoSync   *bool   `json:"auto_sync"`
}

// PATCH /api/admin/credentials/:id
func (s *Server) updateCredential(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	var req updateCredentialReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	existing, err := s.store.GetCredential(c.Request.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if req.Secret != nil && strings.TrimSpace(*req.Secret) != "" {
		if existing.Type == domain.CredentialSSH {
			kp, err := sshkey.ParsePrivateKey([]byte(*req.Secret))
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			if err := s.store.UpdateCredentialKeyMaterial(c.Request.Context(), id, kp.PrivatePEM, kp.Public, kp.Fingerprint); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
		} else if err := s.store.UpdateCredential(c.Request.Context(), id, nil, req.Secret, req.Provider, req.APIBaseURL, req.AutoSync); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	} else {
		// 未改密钥：仍需保存 provider / api_base_url / auto_sync（HTTPS 类型）。
		if existing.Type == domain.CredentialHTTPSToken && (req.Provider != nil || req.APIBaseURL != nil || req.AutoSync != nil) {
			if err := s.store.UpdateCredential(c.Request.Context(), id, nil, nil, req.Provider, req.APIBaseURL, req.AutoSync); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
		}
	}
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if err := s.store.UpdateCredential(c.Request.Context(), id, &name, nil, nil, nil, nil); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	cred, err := s.store.GetCredential(c.Request.Context(), id)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// 若更新后为开启自动同步状态，触发一次异步发现
	if cred.Type == domain.CredentialHTTPSToken && cred.AutoSync && (req.AutoSync != nil || req.Secret != nil || req.Provider != nil || req.APIBaseURL != nil) {
		go func(credID int64) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			if _, err := s.syncer.SyncCredential(ctx, credID, false); err != nil {
				s.log.Warn("凭据更新后自动发现仓库失败", zap.Int64("cred_id", credID), zap.Error(err))
			}
		}(cred.ID)
	}

	c.JSON(http.StatusOK, s.toCredentialResp(cred))
}

// POST /api/admin/credentials/:id/sync  立即执行该凭据的仓库发现与监控同步。
func (s *Server) syncCredential(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	res, err := s.syncer.SyncCredential(c.Request.Context(), id, true)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, res)
}

// POST /api/admin/credentials/sync-all  立即同步所有开启了 auto_sync 的凭据。
func (s *Server) syncAllCredentials(c *gin.Context) {
	results, err := s.syncer.SyncAllCredentials(c.Request.Context(), true)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": results})
}

// DELETE /api/admin/credentials/:id
func (s *Server) deleteCredential(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if err := s.store.DeleteCredential(c.Request.Context(), id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
