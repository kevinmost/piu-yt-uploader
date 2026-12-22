import type {
  AdminOverviewResponse,
  ApprovedCreatorsResponse,
  CabReplaysResponse,
  CommandStatus,
  CreateArcadeRequest,
  CreateArcadeResponse,
  CreateCabResponse,
  DirectoryEntry,
  JobItem,
  MeResponse,
  PlatformMeResponse,
  RotateTokenResponse,
  SlugCheckResponse,
  UpdateArcadeSettingsRequest,
  UpdateArcadeSettingsResponse,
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

  setApprovedCreators(emails: string[]): Promise<ApprovedCreatorsResponse> {
    return fetchJSON<ApprovedCreatorsResponse>("/api/platform/approved-creators", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ emails }),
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

    async logout(): Promise<void> {
      await fetchJSON<{ ok: boolean }>("/auth/logout", { method: "POST" });
    },

    getReplays(cabID: string): Promise<CabReplaysResponse> {
      return fetchJSON<CabReplaysResponse>(`${base}/cabs/${encodeURIComponent(cabID)}/replays`);
    },

    uploadReplay(cabID: string, replayID: string): Promise<{ job: JobItem }> {
      return fetchJSON<{ job: JobItem }>(
        `${base}/cabs/${encodeURIComponent(cabID)}/replays/${encodeURIComponent(replayID)}/upload`,
        { method: "POST" },
      );
    },

    triggerSave(cabID: string): Promise<{ command: CommandStatus }> {
      return fetchJSON<{ command: CommandStatus }>(
        `${base}/cabs/${encodeURIComponent(cabID)}/trigger-save`,
        { method: "POST" },
      );
    },

    getCommand(cmdID: string): Promise<{ command: CommandStatus }> {
      return fetchJSON<{ command: CommandStatus }>(`${base}/commands/${encodeURIComponent(cmdID)}`);
    },

    retryJob(jobID: string): Promise<{ job: JobItem }> {
      return fetchJSON<{ job: JobItem }>(`${base}/jobs/${encodeURIComponent(jobID)}/retry`, {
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

    createCab(id: string, name: string): Promise<CreateCabResponse> {
      return fetchJSON<CreateCabResponse>(`${base}/admin/cabs`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ id, name }),
      });
    },

    async updateCab(
      cabID: string,
      payload: {
        name: string;
        allowed_emails: string[];
        trigger_emails: string[];
        admin_emails: string[];
      },
    ): Promise<void> {
      await fetchJSON<unknown>(`${base}/admin/cabs/${encodeURIComponent(cabID)}`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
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
