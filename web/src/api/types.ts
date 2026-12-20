// JSON shapes of shelf's API (see docs/architecture.md).

export type Kind = 'track' | 'album' | 'playlist' | 'artist' | 'label'
export type SearchType = 'album' | 'track' | 'artist' | 'playlist'
export type ItemState = 'in_library' | 'queued' | 'running' | 'partial' | 'failed'
export type DownloadStatus = 'queued' | 'running' | 'done' | 'partial' | 'failed' | 'canceled' | 'skipped'
export type WrapperState = 'starting' | 'running' | 'signed_out' | 'signing_in' | 'awaiting_code' | 'error'
export type LibrarySourceBy = 'download' | 'import' | 'file' | 'folder'
export type ChangeState = 'queued' | 'writing' | 'done' | 'partial' | 'failed'

export interface Ref { source: string; kind: Kind; id: string }
export interface Quality { codec?: string; bit_depth?: number; sample_rate?: number; hires?: boolean; atmos?: boolean; badge?: string }
export interface ItemStatus { state: ItemState; download_id?: number; tracks_done?: number; tracks_total?: number; tracks_failed?: number; tracks_unavailable?: number; error?: string }
export interface Track { id: string; position: number; disc?: number; title: string; version?: string; artist?: string; explicit?: boolean; duration?: number; quality: Quality; unavailable?: boolean; status?: ItemStatus }
export interface Section { id: string; title: string; items: Item[] }
export interface Item {
  ref: Ref; title: string; version?: string; artist?: string; album?: string; year?: number; release_date?: string
  label?: string; upc?: string; genre?: string; explicit?: boolean; track_count?: number; duration?: number
  cover_url?: string; url?: string; quality: Quality; tracks?: Track[]; sections?: Section[]; status?: ItemStatus
}
export interface Page { items: Item[]; total: number; limit: number; offset: number }
export interface Format { id: string; label: string; description: string; default?: boolean; bit_depth?: number; sample_rate?: number }
export interface Health { ok: boolean; message?: string; detail?: unknown }
export interface Source { id: string; name: string; enabled: boolean; capabilities: { links: boolean; search: Kind[]; resolve: boolean; download: boolean }; formats: Format[]; health: Health }

export interface Download {
  author?: string; author_id?: string | null; id: number; parent_id: number | null; source: string; kind: Kind; item_id: string
  url: string; format: string; title: string; artist: string; cover_url: string; status: DownloadStatus; error: string
  tracks_total: number; tracks_done: number; tracks_failed: number; tracks_unavailable: number; bytes: number
  folder: string; origin: string; origin_user: string; created_at: string; started_at: string | null; finished_at: string | null
}
export interface DownloadTrack {
  position: number; disc: number; item_id: string; title: string; artist: string
  status: 'pending' | 'running' | 'done' | 'skipped' | 'unavailable' | 'failed'
  path: string; codec: string; bit_depth: number; sample_rate: number; size: number; error: string
}
export interface DownloadDetail extends Download { tracks: DownloadTrack[]; children: Download[]; provenance_path: string }
export interface DownloadList { downloads: Download[]; next: number | null }
export interface DownloadEvent extends Pick<Download, 'author' | 'author_id' | 'id' | 'parent_id' | 'status' | 'tracks_done' | 'tracks_total' | 'tracks_failed' | 'tracks_unavailable' | 'bytes' | 'error'> { current: string }

export interface ScanEvent { scanning: boolean; count: number; last_scan: string }
export interface ScanState extends ScanEvent { enabled: boolean; ok: boolean; message: string; address: string; latency_ms: number }
export interface MusicBrainzState { ok: boolean; message: string; latency_ms: number; checked_at: string }
export interface Wrapper { state: WrapperState; storefront: string; since: string; error: string; code_deadline: string | null }
export interface SourceEvent { id: string; ok: boolean; message: string; wrapper?: Wrapper | null }
export interface Telegram { enabled: boolean; connected: boolean; username: string; users: number }
export interface LogLine { time: string; level: string; step: string; text: string }
export interface WrapperLogLine { n: number; time: string; text: string }

export interface LibraryIssue { kind: string; fields?: string[] }
export interface LibrarySource { id: string; name: string; by?: LibrarySourceBy; kind?: string; item_id?: string; download_id?: number; quality?: string; at?: string; link?: string; recorded?: string }
export interface LibraryAlbum {
  id: number; folder: string; title: string; artist: string; year: number; tracks: number; quality: string
  duration: number; size: number; added_at: string; navidrome_id: string; has_mbid: boolean; lamp: boolean
  issues: LibraryIssue[]; source: LibrarySource; cover_v?: string
}
export interface LibraryPage { albums: LibraryAlbum[]; total: number; limit: number; offset: number }
export interface LibraryCount { name: string; albums: number }
export interface LibraryGenres { genres: LibraryCount[]; separators?: string[]; ready: boolean }
export interface LibraryFilters {
  albums: number; issues: number; no_mbid: number; kinds: LibraryCount[]; folders: LibraryCount[]
  sources: { id: string; name: string; albums: number }[]; no_source: number; types: LibraryCount[]
}
export interface LibraryIndex { indexing: boolean; ready: boolean; albums: number; tracks: number; read: number; error: string; last_index?: string | null; upload_dir?: string; cover_names?: string[] }
export interface TagKey { key: string; fields?: string[]; values: string[]; read_only?: boolean }
export interface LibraryTrack {
  id: number; path: string; disc: number; track: number; title: string; artist: string; duration: number
  quality: string; format: string; size: number; revision: string; error: string; issues: LibraryIssue[]
  standard: TagKey[]; extended: TagKey[]; pictures: { type: string; mime: string; description: string }[]
}
export interface LibraryAlbumDetail extends Omit<LibraryAlbum, 'tracks'> { tracks: LibraryTrack[]; stale: boolean }
export interface Suggestion { proposal?: boolean; unrated?: boolean; field: string; values?: string[]; tracks?: Record<string, string[]>; source: string; sources: string[]; confidence: number; anchor?: string; rival?: boolean }
export interface CoverSuggestion { image: string; source: string; confidence: number; anchor?: string }
export interface LibraryAnchor { id: string; by: string; title: string; artist: string; date: string; country: string; tracks: number; url: string; matched: boolean; reason?: string }
export interface Suggestions {
  anchor: LibraryAnchor | null; album: Suggestion[]; tracks: { id: number; suggestions: Suggestion[] }[]
  covers: CoverSuggestion[]; notes: { track?: number; field: string; message: string }[]
  unavailable: { source: string; message: string }[]; fingerprinting: boolean
}
export interface CoverUpload { id: string; mime: string; width: number; height: number; size: number }
export interface ChangeConflict { path: string; key: string }
export interface KeyChange { key: string; before: string[]; after: string[] }
export interface ChangeFile { track_id: number; path: string; kind: 'audio' | 'cover'; written: boolean; revision: string; keys: KeyChange[]; cover_before: string; cover_after: string }
export interface DeletedFolder {
  files: number; bytes: number; albums: { title: string; artist: string }[]; forgot: number
  navidrome: '' | 'waiting' | 'removed' | 'purges' | 'none' | 'failed' | 'off'; navidrome_tracks: number
}
export interface UploadedFolder {
  files: number; audio_files: number; bytes: number; skipped: number; archive?: string; cover_promoted?: string
}
export interface LibraryChange {
  author?: string; author_id?: string | null; id: number; kind: 'save' | 'undo' | 'redo' | 'delete' | 'upload'; target: number | null
  album_id: number; folder: string; title: string; artist: string; state: ChangeState; reason: string; error: string
  undone: boolean; tags: number; cover: boolean; tracks: number; conflicts: ChangeConflict[]; job_id: number | null
  created_at: string; finished_at: string | null; files?: ChangeFile[]; run?: RunSummary; deleted?: DeletedFolder; uploaded?: UploadedFolder; origin?: string | null
}
export interface UploadFileState {
  index: number; source_path: string; dest_path: string; size: number; received: number; audio: boolean; cover_promoted?: boolean
}
export interface UploadSkipped { path: string; reason: string }
export interface UploadSession {
  id: string; state: 'uploading' | 'finishing' | 'done'; folder: string; folder_name: string; archive: boolean
  chunk_bytes: number; files: UploadFileState[]; skipped: UploadSkipped[]; warnings: string[]
  audio_files: number; total_bytes: number; received_bytes: number; cover_promoted?: string
  change_id?: number; indexed?: boolean; indexing?: boolean; albums?: LibraryAlbum[]
}
export interface UploadChunkResult {
  index: number; received: number; size: number; complete: boolean; received_bytes: number; total_bytes: number
}
export interface UploadCheck { ok: boolean; folder?: string; reason?: string; error?: string }
export interface RunSummary { fixes: string[]; albums: number; files: number; skipped: number; failed: number }
export interface RunSelection { albums?: number[]; all?: boolean; q?: string; filter?: string; folder?: string; source?: string; type?: string; except?: number[] }
export interface RunSample { album: string; key: string; before: string; after: string }
export interface RunPreview { selected: number; fixes: { fix: string; albums: number }[]; albums: number; files: number; bytes: number; samples: RunSample[] }
export interface RunLine { at: string; album: string; state: 'done' | 'skipped' | 'failed'; fixes: number; files: number; message: string }
export interface RunProgress {
  id: number; kind: 'save' | 'undo' | 'redo'; fixes: string[]; state: ChangeState; reason: string; error: string
  cancelling: boolean; total: number; done: number; skipped: number; failed: number; files: number
  now: string; now_state: '' | 'writing' | 'analyzing'; log: RunLine[]; created_at: string; finished_at: string | null
}
export interface SaveWarning { kind: string; message: string }
export interface SaveRefusal { error: string; reason: string; track?: number; field?: string; key?: string; confirm?: SaveWarning[] }
