import { apiClient } from './client'

export type MediaCreationStatus = 'queued' | 'processing' | 'succeeded' | 'failed' | 'indeterminate'
export type MediaCreationAssetSource = 'upstream_url' | 'r2' | 'inline_omitted'

export interface MediaCreationAsset {
  url?: string
  source: MediaCreationAssetSource
  size?: string
  output_format?: string
  background?: string
  z_index?: number | null
  name?: string
  expires_at?: string | null
}

export interface MediaCreationRecord {
  id: number
  user_id: number
  api_key_id: number
  group_id?: number | null
  platform: string
  media_type: 'image' | 'video' | 'audio' | string
  mode: 'sync' | 'async' | string
  task_id?: string
  request_id?: string
  requested_model: string
  upstream_model?: string
  prompt_summary?: string
  size?: string
  input_image_count: number
  output_count: number
  status: MediaCreationStatus
  progress: number
  assets: MediaCreationAsset[]
  duration_ms?: number | null
  rate_multiplier: number
  total_cost: number
  actual_cost: number
  error_message?: string
  created_at: string
  updated_at: string
  completed_at?: string | null
}

export interface MediaCreationListParams {
  page?: number
  page_size?: number
  media_type?: string
  mode?: string
  status?: string
  model?: string
  start_date?: string
  end_date?: string
}

export interface MediaCreationListResponse {
  items: MediaCreationRecord[]
  total: number
  page: number
  page_size: number
  pages: number
  retention_days: number
}

export async function listCreations(params: MediaCreationListParams = {}): Promise<MediaCreationListResponse> {
  const { data } = await apiClient.get<MediaCreationListResponse>('/creations', { params })
  return data
}

export async function getCreation(id: number): Promise<MediaCreationRecord> {
  const { data } = await apiClient.get<MediaCreationRecord>(`/creations/${id}`)
  return data
}

export async function deleteCreation(id: number): Promise<{ deleted: boolean }> {
  const { data } = await apiClient.delete<{ deleted: boolean }>(`/creations/${id}`)
  return data
}
