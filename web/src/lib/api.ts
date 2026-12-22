import type {
  AdminOverviewResponse,
  BillingStatus,
  CabReplaysResponse,
  CommandStatus,
  ConfigureOAuthRequest,
  CreateCabResponse,
  DeployProgressEvent,
  DeployRequest,
  DeployResult,
  DirectoryCheckResponse,
  DirectoryRegisterResponse,
  HubMeResponse,
  JobItem,
  MeResponse,
  ProjectSummary,
  PublicArcadeEntry,
  RotateTokenResponse,
  ServerUpdateResponse,
  ServerVersionResponse,
} from "../types";
import { getStoredToken, trimTrailingSlash } from "./hub";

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

export function createArcadeAPI(rawAPIBase: string) {
  const apiBase = trimTrailingSlash(rawAPIBase);
  const federated = apiBase !== "";

  async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
    const headers = new Headers(init.headers);
    if (federated) {
      const tok = getStoredToken(apiBase);
      if (tok) headers.set("Authorization", `Bearer ${tok}`);
    }
    const resp = await fetch(federated ? apiBase + path : path, {
      ...init,
      headers,
      credentials: federated ? "omit" : "same-origin",
    });
    if (!resp.ok) {
      throw await readError(resp, `Request failed (HTTP ${resp.status})`);
    }
    return (await resp.json()) as T;
  }

  return {
    apiBase,
    federated,

    async exchangeAuthCode(code: string): Promise<{ session_token: string }> {
      return request<{ session_token: string }>("/api/auth/exchange", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ code }),
      });
    },

    async getMe(): Promise<MeResponse> {
      return request<MeResponse>("/api/me");
    },

    async logout(): Promise<void> {
      await request<{ ok: boolean }>("/auth/logout", { method: "POST" });
    },

    async getReplays(cabID: string): Promise<CabReplaysResponse> {
      return request<CabReplaysResponse>(`/api/cabs/${encodeURIComponent(cabID)}/replays`);
    },

    async uploadReplay(cabID: string, replayID: string): Promise<{ job: JobItem }> {
      return request<{ job: JobItem }>(
        `/api/cabs/${encodeURIComponent(cabID)}/replays/${encodeURIComponent(replayID)}/upload`,
        { method: "POST" },
      );
    },

    async triggerSave(cabID: string): Promise<{ command: CommandStatus }> {
      return request<{ command: CommandStatus }>(
        `/api/cabs/${encodeURIComponent(cabID)}/trigger-save`,
        { method: "POST" },
      );
    },

    async getCommand(cmdID: string): Promise<{ command: CommandStatus }> {
      return request<{ command: CommandStatus }>(`/api/commands/${encodeURIComponent(cmdID)}`);
    },

    async retryJob(jobID: string): Promise<{ job: JobItem }> {
      return request<{ job: JobItem }>(`/api/jobs/${encodeURIComponent(jobID)}/retry`, {
        method: "POST",
      });
    },

    async getAdminOverview(): Promise<AdminOverviewResponse> {
      return request<AdminOverviewResponse>("/api/admin/overview");
    },

    async getAdminVersion(force = false): Promise<ServerVersionResponse> {
      return request<ServerVersionResponse>(force ? "/api/admin/version?force=1" : "/api/admin/version");
    },

    async triggerServerUpdate(tag: string): Promise<ServerUpdateResponse> {
      return request<ServerUpdateResponse>("/api/admin/server-update", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ tag }),
      });
    },

    async createCab(id: string, name: string): Promise<CreateCabResponse> {
      return request<CreateCabResponse>("/api/admin/cabs", {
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
      await request<unknown>(`/api/admin/cabs/${encodeURIComponent(cabID)}`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    async rotateCabToken(cabID: string): Promise<RotateTokenResponse> {
      return request<RotateTokenResponse>(`/api/admin/cabs/${encodeURIComponent(cabID)}/rotate-token`, {
        method: "POST",
      });
    },

    async deleteCab(cabID: string): Promise<void> {
      await request<unknown>(`/api/admin/cabs/${encodeURIComponent(cabID)}`, {
        method: "DELETE",
      });
    },
  };
}

export type ArcadeAPI = ReturnType<typeof createArcadeAPI>;

async function hubJSON<T>(path: string, init: RequestInit = {}): Promise<T> {
  const resp = await fetch(path, init);
  if (!resp.ok) {
    throw await readError(resp, `Request failed (HTTP ${resp.status})`);
  }
  return (await resp.json()) as T;
}

export const hubAPI = {
  getMe(): Promise<HubMeResponse> {
    return hubJSON<HubMeResponse>("/admin/deploy/api/me");
  },

  async logout(): Promise<void> {
    await fetch("/admin/deploy/api/logout", { method: "POST" });
  },

  async getProjects(): Promise<ProjectSummary[]> {
    const data = await hubJSON<{ projects?: ProjectSummary[] }>("/admin/deploy/api/projects");
    return data.projects || [];
  },

  getBilling(projectID: string): Promise<BillingStatus> {
    return hubJSON<BillingStatus>(`/admin/deploy/api/billing?project_id=${encodeURIComponent(projectID)}`);
  },

  checkSlug(slug: string): Promise<DirectoryCheckResponse> {
    return hubJSON<DirectoryCheckResponse>(`/admin/deploy/api/directory/check?slug=${encodeURIComponent(slug)}`);
  },

  getDirectoryEntry(slug: string): Promise<PublicArcadeEntry> {
    return hubJSON<PublicArcadeEntry>(`/api/directory/${encodeURIComponent(slug)}`);
  },

  registerDirectory(payload: { name: string; slug: string; api_url: string }): Promise<DirectoryRegisterResponse> {
    return hubJSON<DirectoryRegisterResponse>("/admin/deploy/api/directory", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
  },

  configureOAuth(payload: ConfigureOAuthRequest): Promise<{ ok: boolean; oauth_ready: boolean }> {
    return hubJSON<{ ok: boolean; oauth_ready: boolean }>("/admin/deploy/api/oauth", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
  },

  async deployStream(
    payload: DeployRequest,
    handlers: {
      onProgress: (ev: DeployProgressEvent) => void;
      onError: (message: string) => void;
      onComplete: (result: DeployResult) => void;
    },
  ): Promise<void> {
    const resp = await fetch("/admin/deploy/api/deploy", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
    if (!resp.ok) {
      throw await readError(resp, `Deploy failed (HTTP ${resp.status})`);
    }
    if (!resp.body) {
      throw new APIError("Streaming response body was empty.", 500);
    }

    const reader = resp.body.getReader();
    const decoder = new TextDecoder();
    let buffer = "";

    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      buffer += decoder.decode(value, { stream: true });
      const chunks = buffer.split("\n\n");
      buffer = chunks.pop() || "";

      for (const chunk of chunks) {
        let eventName = "message";
        const dataLines: string[] = [];
        for (const line of chunk.split("\n")) {
          if (line.startsWith("event:")) {
            eventName = line.slice(6).trim();
          } else if (line.startsWith("data:")) {
            dataLines.push(line.slice(5).trim());
          }
        }
        if (dataLines.length === 0) continue;
        const raw = dataLines.join("\n");
        if (eventName === "progress") {
          handlers.onProgress(JSON.parse(raw) as DeployProgressEvent);
        } else if (eventName === "error") {
          const parsed = JSON.parse(raw) as { error?: string };
          handlers.onError(parsed.error || "Deployment failed.");
        } else if (eventName === "complete") {
          handlers.onComplete(JSON.parse(raw) as DeployResult);
        }
      }
    }
  },
};
