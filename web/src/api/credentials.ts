import { http } from './client'

export type CredentialType = 'ssh' | 'https_token'

export type Provider = 'github' | 'gitlab' | 'gitee' | 'gitea'

export interface Credential {
  id: number
  name: string
  type: CredentialType
  public_key?: string
  fingerprint?: string
  provider?: string
  api_base_url?: string
  auto_sync?: boolean
  last_sync_at?: string
  sync_status?: string
  secret_set?: boolean
  secret_masked?: string
  created_at: string
}

export interface CredentialWithKey extends Credential {
  private_key?: string // 仅创建自动生成 SSH 密钥时一次性返回
}

export interface CredentialSyncResult {
  credential_id: number
  credential_name: string
  discovered: number
  created: number
  updated: number
  hook_failed: number
  summary: string
  error?: string
}

export const credentialApi = {
  list: () => http.get<{ items: Credential[] }>('/api/admin/credentials').then(r => r.data.items),
  create: (body: {
    name: string
    type: CredentialType
    secret?: string
    provider?: string
    api_base_url?: string
    auto_sync?: boolean
  }) => http.post<CredentialWithKey>('/api/admin/credentials', body).then(r => r.data),
  update: (
    id: number,
    body: {
      name?: string
      secret?: string
      provider?: string
      api_base_url?: string
      auto_sync?: boolean
    }
  ) => http.patch<Credential>(`/api/admin/credentials/${id}`, body).then(r => r.data),
  sync: (id: number) =>
    http.post<CredentialSyncResult>(`/api/admin/credentials/${id}/sync`).then(r => r.data),
  syncAll: () =>
    http.post<{ items: CredentialSyncResult[] }>('/api/admin/credentials/sync-all').then(r => r.data.items),
  remove: (id: number) => http.delete(`/api/admin/credentials/${id}`).then(r => r.data),
}
