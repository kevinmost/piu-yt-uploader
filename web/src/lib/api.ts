import type {
  AdminOverviewResponse,
  ArcadeAdminUser,
  CabTimelineResponse,
  ClipItem,
  CommandStatus,
  CreateArcadeRequest,
  CreateArcadeResponse,
  CreateCabRequest,
  CreateCabResponse,
  CreateInviteResponse,
  DirectoryEntry,
  ExtractClipRequest,
  JobItem,
  JoinCabRequest,
  JoinCabResponse,
  MeResponse,
  PlatformMeResponse,
  RedeemCoAdminResponse,
  RedeemInviteResponse,
  RotateTokenResponse,
  SlugCheckResponse,
  UpdateArcadeSettingsRequest,
  UpdateArcadeSettingsResponse,
  UpdateCabRequest,
  UpdateCabResponse,
  UpdateMemberRequest,
  UpdateMemberResponse,
} from "../types";

export class APIError extends Error {
  status: number;
  code?: string;

  constructor(message: string, status: number, code?: string) {
    super(message);
    this.name = "APIError";
    this.status = status;
    this.code = code;
  }
}

async function readError(resp: Response, fallback: string): Promise<APIError> {
  const data = (await resp.json().catch(() => ({}))) as { error?: string; error_code?: string };
  return new APIError(data.error || fallback, resp.status, data.error_code);
}

async function fetchJSON<T>(path: string, init: RequestInit = {}): Promise<T> {
  const resp = await fetch(path, {
    ...init,
    credentials: "same-origin",
  });
  if (!resp.ok) {
    throw await readError(resp, `Request failed (HTTP ${resp.status})`);
  }
  return (await resp.json()) as T;
}

export const platformAPI = {
  getMe(): Promise<PlatformMeResponse> {
    return fetchJSON<PlatformMeResponse>("/api/platform/me");
  },

  checkSlug(slug: string): Promise<SlugCheckResponse> {
    return fetchJSON<SlugCheckResponse>(
      `/api/platform/slug-check?slug=${encodeURIComponent(slug)}`,
    );
  },

  createArcade(payload: CreateArcadeRequest): Promise<CreateArcadeResponse> {
    return fetchJSON<CreateArcadeResponse>("/api/platform/arcades", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
  },

  createInvite(
    label: string,
    kind: "arcade_create" | "super_admin" = "arcade_create",
  ): Promise<CreateInviteResponse> {
    return fetchJSON<CreateInviteResponse>("/api/platform/invites", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ kind, label }),
    });
  },

  deleteInvite(code: string): Promise<{ ok: boolean }> {
    return fetchJSON<{ ok: boolean }>(`/api/platform/invites/${encodeURIComponent(code)}`, {
      method: "DELETE",
    });
  },

  redeemInvite(
    inviteCode: string,
    expectedKind?: "super_admin" | "arcade_coadmin",
  ): Promise<RedeemInviteResponse> {
    return fetchJSON<RedeemInviteResponse>("/api/platform/redeem-invite", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(
        expectedKind
          ? { invite_code: inviteCode, expected_kind: expectedKind }
          : { invite_code: inviteCode },
      ),
    });
  },

  redeemCoAdmin(inviteCode: string): Promise<RedeemCoAdminResponse> {
    return fetchJSON<RedeemCoAdminResponse>("/api/platform/redeem-coadmin", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ invite_code: inviteCode }),
    });
  },

  removeSuperAdmin(sub: string): Promise<{ ok: boolean }> {
    return fetchJSON<{ ok: boolean }>(`/api/platform/super-admins/${encodeURIComponent(sub)}`, {
      method: "DELETE",
    });
  },

  deleteArcade(slug: string): Promise<{ ok: boolean }> {
    return fetchJSON<{ ok: boolean }>(`/api/platform/arcades/${encodeURIComponent(slug)}`, {
      method: "DELETE",
    });
  },

  getDirectoryEntry(slug: string): Promise<DirectoryEntry> {
    return fetchJSON<DirectoryEntry>(`/api/directory/${encodeURIComponent(slug)}`);
  },

  async logout(): Promise<void> {
    await fetch("/auth/logout", { method: "POST", credentials: "same-origin" });
  },
};

export function createArcadeAPI(slug: string) {
  const encodedSlug = encodeURIComponent(slug);
  const base = `/api/arcades/${encodedSlug}`;

  return {
    slug,
    base,

    getMe(): Promise<MeResponse> {
      return fetchJSON<MeResponse>(`${base}/me`);
    },

    updateProfile(payload: {
      display_name?: string;
      auto_save_sessions?: boolean;
    }): Promise<{ display_name: string; auto_save_sessions: boolean }> {
      return fetchJSON<{ display_name: string; auto_save_sessions: boolean }>(`${base}/profile`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    disconnectYouTube(): Promise<{ ok: boolean }> {
      return fetchJSON<{ ok: boolean }>(`${base}/youtube`, { method: "DELETE" });
    },

    async logout(): Promise<void> {
      await fetchJSON<{ ok: boolean }>("/auth/logout", { method: "POST" });
    },

    joinCab(cabID: string, payload: JoinCabRequest): Promise<JoinCabResponse> {
      return fetchJSON<JoinCabResponse>(`${base}/cabs/${encodeURIComponent(cabID)}/join`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    getTimeline(cabID: string, opts?: { autoFlush?: boolean }): Promise<CabTimelineResponse> {
      const qs = opts?.autoFlush ? "?auto_flush=1" : "";
      return fetchJSON<CabTimelineResponse>(
        `${base}/cabs/${encodeURIComponent(cabID)}/dvr/timeline${qs}`,
      );
    },

    splitDVR(cabID: string): Promise<{ command: CommandStatus }> {
      return fetchJSON<{ command: CommandStatus }>(
        `${base}/cabs/${encodeURIComponent(cabID)}/dvr/split`,
        { method: "POST" },
      );
    },

    getCommand(cmdID: string): Promise<{ command: CommandStatus }> {
      return fetchJSON<{ command: CommandStatus }>(`${base}/commands/${encodeURIComponent(cmdID)}`);
    },

    extractClip(cabID: string, payload: ExtractClipRequest): Promise<{ clip: ClipItem }> {
      return fetchJSON<{ clip: ClipItem }>(`${base}/cabs/${encodeURIComponent(cabID)}/clips`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    uploadClip(clipID: string, title?: string): Promise<{ job: JobItem }> {
      return fetchJSON<{ job: JobItem }>(`${base}/clips/${encodeURIComponent(clipID)}/upload`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(title ? { title } : {}),
      });
    },

    deleteClip(clipID: string): Promise<{ ok: boolean }> {
      return fetchJSON<{ ok: boolean }>(`${base}/clips/${encodeURIComponent(clipID)}`, {
        method: "DELETE",
      });
    },

    retryJob(jobID: string): Promise<{ job: JobItem }> {
      return fetchJSON<{ job: JobItem }>(`${base}/jobs/${encodeURIComponent(jobID)}/retry`, {
        method: "POST",
      });
    },

    setJobArchived(jobID: string, archived: boolean): Promise<{ job: JobItem }> {
      return fetchJSON<{ job: JobItem }>(`${base}/jobs/${encodeURIComponent(jobID)}/archive`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ archived }),
      });
    },

    archiveAllJobs(): Promise<{ archived_count: number }> {
      return fetchJSON<{ archived_count: number }>(`${base}/jobs/archive-all`, {
        method: "POST",
      });
    },

    getAdminOverview(): Promise<AdminOverviewResponse> {
      return fetchJSON<AdminOverviewResponse>(`${base}/admin/overview`);
    },

    updateSettings(payload: UpdateArcadeSettingsRequest): Promise<UpdateArcadeSettingsResponse> {
      return fetchJSON<UpdateArcadeSettingsResponse>(`${base}/admin/settings`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    createCoAdminInvite(label: string): Promise<CreateInviteResponse> {
      return fetchJSON<CreateInviteResponse>(`${base}/admin/coadmin-invites`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ label }),
      });
    },

    deleteCoAdminInvite(code: string): Promise<{ ok: boolean }> {
      return fetchJSON<{ ok: boolean }>(
        `${base}/admin/coadmin-invites/${encodeURIComponent(code)}`,
        { method: "DELETE" },
      );
    },

    addArcadeAdmin(userSub: string): Promise<{ admin_users: ArcadeAdminUser[] }> {
      return fetchJSON<{ admin_users: ArcadeAdminUser[] }>(`${base}/admin/admins`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ user_sub: userSub }),
      });
    },

    removeArcadeAdmin(userSub: string): Promise<{ admin_users: ArcadeAdminUser[] }> {
      return fetchJSON<{ admin_users: ArcadeAdminUser[] }>(
        `${base}/admin/admins/${encodeURIComponent(userSub)}`,
        { method: "DELETE" },
      );
    },

    createCab(payload: CreateCabRequest): Promise<CreateCabResponse> {
      return fetchJSON<CreateCabResponse>(`${base}/admin/cabs`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    updateCab(cabID: string, payload: UpdateCabRequest): Promise<UpdateCabResponse> {
      return fetchJSON<UpdateCabResponse>(`${base}/admin/cabs/${encodeURIComponent(cabID)}`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    testCabDetection(cabID: string): Promise<{ command: CommandStatus }> {
      return fetchJSON<{ command: CommandStatus }>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/test-detection`,
        { method: "POST" },
      );
    },

    setMemberGameTag(
      userSub: string,
      gameType: string,
      tag: string,
    ): Promise<{ ok: boolean; tag: string }> {
      return fetchJSON<{ ok: boolean; tag: string }>(`${base}/admin/game-tags`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ user_sub: userSub, game_type: gameType, tag }),
      });
    },

    updateMember(
      cabID: string,
      userSub: string,
      payload: UpdateMemberRequest,
    ): Promise<UpdateMemberResponse> {
      return fetchJSON<UpdateMemberResponse>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/members/${encodeURIComponent(userSub)}`,
        {
          method: "PUT",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(payload),
        },
      );
    },

    deleteMember(cabID: string, userSub: string): Promise<{ ok: boolean }> {
      return fetchJSON<{ ok: boolean }>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/members/${encodeURIComponent(userSub)}`,
        { method: "DELETE" },
      );
    },

    rotateCabToken(cabID: string): Promise<RotateTokenResponse> {
      return fetchJSON<RotateTokenResponse>(
        `${base}/admin/cabs/${encodeURIComponent(cabID)}/rotate-token`,
        { method: "POST" },
      );
    },

    async deleteCab(cabID: string): Promise<void> {
      await fetchJSON<unknown>(`${base}/admin/cabs/${encodeURIComponent(cabID)}`, {
        method: "DELETE",
      });
    },
  };
}

export type ArcadeAPI = ReturnType<typeof createArcadeAPI>;
