// Written by qt ts from the Go code. Do not edit.
import { request } from './client'

export interface Page<T> { items: T[]; pagination: { page: number; pageSize: number; total: number } }
export interface PageQuery { page: number; pageSize: number }
export type Account = { id: string; createdAt: string; by?: string; name: string; role: Role; tags: Tag[]; avatar: string; manager: Account | null; note?: string; extra: Record<string, number>; meta: unknown; price: unknown; Plain: boolean }
export type Profile = { name: string; bio: string; phone: string | null }
export type Role = 'member' | 'owner'
export type Tag = string

export const server = {
  listAccounts: (q: PageQuery) => request<Page<Account>>('GET', `/v1/accounts?page=${q.page}&pageSize=${q.pageSize}`),
  getAccount: (account: string) => request<Account>('GET', `/v1/accounts/${encodeURIComponent(account)}`),
  deleteFile: (account: string, file: string) => request<null>('DELETE', `/v1/accounts/${encodeURIComponent(account)}/files/${encodeURIComponent(file)}`),
  putProfile: (account: string, v: { name: string; bio?: string; phone?: string }) => request<Profile>('PUT', `/v1/accounts/${encodeURIComponent(account)}/profile`, v),
  search: (v: { q: string; tags?: Tag[] }) => request<{ total: number; hits: string[] }>('POST', `/v1/search`, v),
  wrapA: () => request<{ data: Profile }>('GET', `/v1/wrap/a`),
  wrapB: () => request<{ data: number }>('GET', `/v1/wrap/b`),
}
