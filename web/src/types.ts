export type ArcadeMode = "" | "player" | "admin";

export interface HubPageConfig {
  base_url: string;
  host: string;
  github_repo: string;
  version: string;
  contact_email: string;
  slug: string;
  name: string;
  mode: ArcadeMode;
}

export interface RecentArcade {
  slug: string;
  name: string;
  lastVisited?: number;
}

export interface DirectoryEntry {
  slug: string;
  name: string;
}

export type InviteKind = "super_admin" | "arcade_create" | "arcade_coadmin";

export interface InviteCodeItem {
  code: string;
  kind: InviteKind;
  arcade_slug?: string;
  label?: string;
  created_by_sub?: string;
  redeemed_by_sub?: string;
  redeemed_at?: string;
  created_at: string;
  expires_at: string;
}

export interface PlatformUser {
  sub: string;
}

export interface PlatformArcadeSummary {
  slug: string;
  name: string;
  timezone: string;
  title_prefix: string;
  coadmin_count?: number;
  created_at?: string;
}

export interface PlatformMeResponse {
  authenticated: boolean;
  oauth_configured: boolean;
  needs_bootstrap?: boolean;
  user?: PlatformUser;
  is_super_admin: boolean;
  super_admin_subs?: string[];
  my_arcades: PlatformArcadeSummary[];
  all_arcades?: PlatformArcadeSummary[];
  invite_codes?: InviteCodeItem[];
}

export interface SlugCheckResponse {
  available: boolean;
  error?: string;
}

export interface CreateArcadeRequest {
  invite_code?: string;
  name: string;
  slug: string;
  timezone: string;
  title_prefix: string;
}

export interface CreateArcadeResponse {
  arcade: PlatformArcadeSummary;
}

export interface CreateInviteResponse {
  invite: InviteCodeItem;
}

export interface RedeemInviteResponse {
  kind: "super_admin" | "arcade_coadmin";
  is_super_admin?: boolean;
  arcade?: PlatformArcadeSummary;
}

export interface RedeemCoAdminResponse {
  arcade: PlatformArcadeSummary;
}

export interface ArcadeInfo {
  slug: string;
  name: string;
  timezone: string;
  title_prefix: string;
}

export interface UserProfile {
  sub: string;
  display_name?: string;
  is_arcade_admin: boolean;
  is_any_cab_admin: boolean;
  youtube_connected: boolean;
  needs_reconnect: boolean;
  auto_save_sessions?: boolean;
  game_tags?: Record<string, string>;
}

export type MembershipStatus = "none" | "pending" | "approved" | "blocked";
export type MembershipRole = "" | "member" | "admin";

export interface CabView {
  id: string;
  name: string;
  game_type?: string;
  obs_capture_source?: string;
  obs_sources?: string[];
  auto_save_disabled?: boolean;
  online: boolean;
  obs_connected: boolean;
  recording_active: boolean;
  split_supported: boolean;
  recording_error?: string;
  dvr_chunk_count: number;
  dvr_retention_hours: number;
  dvr_span_sec: number;
  last_seen_at: string;
  membership_status: MembershipStatus;
  membership_role: MembershipRole;
  display_name: string;
  can_admin: boolean;
}

export interface GameProfile {
  id: string;
  name: string;
}

export interface DVRAnnotationPlayer {
  label: string;
  user_sub?: string;
  raw_tag: string;
  mapped: boolean;
  is_me: boolean;
}

export interface DVRAnnotationItem {
  start_time: string;
  end_time: string;
  side?: number;
  players: DVRAnnotationPlayer[];
}

export interface DVRSongPlayer {
  label: string;
  user_sub?: string;
  raw_tag?: string;
  side?: number;
  chart?: string;
  score?: number;
  mapped: boolean;
  is_me: boolean;
}

export interface DVRSongItem {
  start_time: string;
  end_time: string;
  title: string;
  players: DVRSongPlayer[];
}

export interface TestDetectionRegion {
  key: string;
  label: string;
  ocr_text: string;
  /** Box position as fractions of the frame; absent from daemons before v0.6.16. */
  x?: number;
  y?: number;
  w?: number;
  h?: number;
  image_data_url?: string;
}

export interface TestDetectionSongPlayer {
  raw_tag?: string;
  side?: number;
  chart?: string;
  score?: number;
}

export interface TestDetectionSong {
  title?: string;
  players?: TestDetectionSongPlayer[];
}

export interface TestDetectionResult {
  tags: string[];
  ignored_rivals?: string[];
  is_stage_result?: boolean;
  song?: TestDetectionSong;
  regions?: TestDetectionRegion[];
  frame_data_url?: string;
}

export type CabMemberStatus = "pending" | "approved" | "blocked";
export type CabMemberRole = "member" | "admin";

export interface CabMemberView {
  cab_id: string;
  arcade_slug: string;
  user_sub: string;
  display_name: string;
  status: CabMemberStatus;
  role: CabMemberRole;
  created_at: string;
  updated_at: string;
}

export interface JoinCabRequest {
  display_name: string;
}

export interface JoinCabResponse {
  membership: CabMemberView;
}

export interface DVRChunkItem {
  id: string;
  filename: string;
  start_time: string;
  end_time: string;
  duration_sec: number;
  size_bytes: number;
  sprite_url: string;
  sprite_cols: number;
  sprite_rows: number;
  sprite_tile_w: number;
  sprite_tile_h: number;
  sprite_interval_sec: number;
  sprite_frames: number;
  frame_url_template?: string;
  hd_frames?: number;
  waveform_peaks?: string;
  waveform_interval_ms?: number;
}

export interface CabTimelineResponse {
  cab: CabView;
  chunks: DVRChunkItem[];
  annotations?: DVRAnnotationItem[];
  songs?: DVRSongItem[];
  auto_flush_command?: CommandStatus;
}

export type ClipStatus = "queued" | "extracting" | "uploading" | "ready" | "failed";

export interface ClipItem {
  id: string;
  cab_id: string;
  cab_name?: string;
  title: string;
  start_time: string;
  end_time: string;
  duration_sec: number;
  size_bytes: number;
  bytes_uploaded: number;
  status: ClipStatus;
  status_detail: string;
  error_message?: string;
  auto_saved?: boolean;
  video_url?: string;
  download_url?: string;
  created_at: string;
  updated_at: string;
  expires_at: string;
}

export interface ExtractClipRequest {
  start_time: string;
  end_time: string;
  title: string;
}

export type JobStatus = "queued" | "uploading" | "done" | "failed";

export interface JobItem {
  id: string;
  cab_id: string;
  cab_name?: string;
  clip_id: string;
  title: string;
  status: JobStatus;
  status_detail: string;
  bytes_uploaded: number;
  bytes_total: number;
  duration_sec: number;
  youtube_video_id?: string;
  error_code?: string;
  error_message?: string;
  archived?: boolean;
  can_retry: boolean;
  created_at: string;
  updated_at: string;
}

export interface MeResponse {
  authenticated: boolean;
  oauth_configured: boolean;
  arcade: ArcadeInfo;
  supported_games?: GameProfile[];
  user?: UserProfile;
  cabs?: CabView[];
  clips?: ClipItem[];
  jobs?: JobItem[];
}

export type CommandStatusValue = "pending" | "running" | "done" | "failed";

export interface CommandStatus {
  id: string;
  cab_id: string;
  type: string;
  requested_by_sub: string;
  status: CommandStatusValue;
  status_detail?: string;
  error_message?: string;
  result_json?: string;
  created_at: string;
  updated_at: string;
  expires_at: string;
}

export interface AdminArcadeSettings {
  slug: string;
  name: string;
  timezone: string;
  title_prefix: string;
  coadmin_count: number;
}

export interface AdminCabSummary {
  id: string;
  name: string;
  game_type?: string;
  obs_capture_source?: string;
  obs_sources?: string[];
  auto_save_disabled?: boolean;
  tunnel_enabled?: boolean;
  online: boolean;
  obs_connected: boolean;
  recording_active: boolean;
  split_supported: boolean;
  recording_error?: string;
  dvr_chunk_count: number;
  dvr_retention_hours: number;
  dvr_span_sec: number;
  obs_version?: string;
  daemon_version?: string;
  last_seen_at: string;
  can_delete: boolean;
  members: CabMemberView[];
}

export interface ArcadeAdminUser {
  user_sub: string;
  display_name: string;
  is_owner: boolean;
}

export interface AdminGameTagMember {
  user_sub: string;
  display_name: string;
  game_tags?: Record<string, string>;
}

export interface AdminUnmappedTag {
  game_type: string;
  tag: string;
  last_seen_at: string;
  cab_name: string;
}

export interface AdminOverviewResponse {
  arcade: AdminArcadeSettings;
  is_arcade_admin: boolean;
  is_arcade_owner: boolean;
  is_super_admin?: boolean;
  admin_users?: ArcadeAdminUser[];
  coadmin_invites?: InviteCodeItem[];
  supported_games?: GameProfile[];
  game_tag_members?: AdminGameTagMember[];
  recent_unmapped_tags?: AdminUnmappedTag[];
  server_version: string;
  desired_daemon_version: string;
  public_url: string;
  cabs: AdminCabSummary[];
}

export interface UpdateArcadeSettingsRequest {
  name: string;
  timezone: string;
  title_prefix: string;
}

export interface UpdateArcadeSettingsResponse {
  arcade: AdminArcadeSettings;
}

export interface CreateCabRequest {
  id: string;
  name: string;
}

export interface CreateCabResponse {
  cab: AdminCabSummary;
  cab_token?: string;
}

export interface UpdateCabRequest {
  name?: string;
  game_type?: string;
  obs_capture_source?: string;
  auto_save_disabled?: boolean;
  tunnel_enabled?: boolean;
}

export interface UpdateCabResponse {
  cab: AdminCabSummary;
}

export interface UpdateMemberRequest {
  status: "approved" | "blocked";
}

export interface UpdateMemberResponse {
  membership: CabMemberView;
}

export interface RotateTokenResponse {
  cab_token?: string;
}
