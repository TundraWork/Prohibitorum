import {
  MutationObserver,
  type QueryClient,
  QueryObserver,
} from "@tanstack/react-query";
import { waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { type ApiError, isCancellation } from "@/api/errors";
import {
  logoutMutationOptions,
  renameCredentialMutationOptions,
  updateProfileMutationOptions,
} from "@/api/mutations";
import {
  authStatusQueryOptions,
  clearSessionQueries,
  groupMatchesListOptions,
  latestConnectionTestQueryOptions,
  publicConfigQueryOptions,
  sessionQueryOptions,
} from "@/api/queries";
import { createQueryClient } from "@/app/query-client";

const fetchBoundary = vi.fn<(request: Request) => Promise<Response>>();
const clients: QueryClient[] = [];

beforeEach(() => {
  fetchBoundary.mockReset();
  vi.stubGlobal("fetch", fetchBoundary);
});

afterEach(() => {
  vi.useRealTimers();
  for (const client of clients) client.clear();
  clients.length = 0;
  vi.unstubAllGlobals();
});

function createClient() {
  const notices = vi.fn<(error: unknown) => void>();
  const queryClient = createQueryClient(notices);
  clients.push(queryClient);
  return { queryClient, notices };
}

describe("shared server state", () => {
  it("treats only 401 no_session as anonymous without an error notification", async () => {
    const { queryClient, notices } = createClient();
    fetchBoundary.mockResolvedValueOnce(
      Response.json(
        { code: "no_session", requestId: "anonymous" },
        { status: 401 },
      ),
    );
    expect(await queryClient.query(sessionQueryOptions())).toBeNull();
    expect(notices).not.toHaveBeenCalled();

    for (const [status, code] of [
      [401, "bad_credentials"],
      [401, "sudo_required"],
      [403, "account_disabled"],
      [503, "maintenance_mode"],
      [500, "no_session"],
    ] as const) {
      fetchBoundary.mockResolvedValueOnce(
        Response.json({ code, requestId: "session-error" }, { status }),
      );
      await expect(
        queryClient.query(sessionQueryOptions()),
      ).rejects.toMatchObject({ status, code });
    }
    // Maintenance is not reported: it takes the reader to the maintenance page.
    expect(
      notices.mock.calls.map(([error]) => (error as ApiError).code),
    ).toEqual([
      "bad_credentials",
      "sudo_required",
      "account_disabled",
      "no_session",
    ]);
  });

  it("notifies once for a failed shared query and separately for independent failures", async () => {
    const { queryClient, notices } = createClient();
    fetchBoundary.mockImplementation(async () =>
      Response.json(
        { code: "server_error", requestId: "request-query" },
        { status: 500 },
      ),
    );
    const first = new QueryObserver(queryClient, authStatusQueryOptions());
    const second = new QueryObserver(queryClient, authStatusQueryOptions());
    const unsubscribeFirst = first.subscribe(() => {});
    const unsubscribeSecond = second.subscribe(() => {});
    try {
      await waitFor(() => {
        expect(first.getCurrentResult().isError).toBe(true);
        expect(second.getCurrentResult().isError).toBe(true);
      });
      expect(fetchBoundary).toHaveBeenCalledTimes(1);
      expect(notices).toHaveBeenCalledTimes(1);

      await expect(
        queryClient.query(publicConfigQueryOptions()),
      ).rejects.toMatchObject({ status: 500 });
      expect(notices).toHaveBeenCalledTimes(2);
    } finally {
      unsubscribeFirst();
      unsubscribeSecond();
    }
  });

  it("cancels and removes only protected queries before an old response can refill them", async () => {
    const { queryClient, notices } = createClient();
    let release!: (response: Response) => void;
    let requestSignal: AbortSignal | undefined;
    fetchBoundary.mockImplementation((request) => {
      requestSignal = request.signal;
      return new Promise<Response>((resolve) => {
        release = resolve;
      });
    });
    queryClient.setQueryData(["public", "config"], {
      instanceName: "Public instance",
    });
    await queryClient.query({
      queryKey: ["credential-details", 7],
      meta: { requiresSession: true },
      queryFn: async () => ({ nickname: "Old account key" }),
    });
    const pending = queryClient
      .query(sessionQueryOptions())
      .catch((error: unknown) => error);
    await waitFor(() => expect(requestSignal).toBeDefined());

    await clearSessionQueries(queryClient);
    expect(requestSignal?.aborted).toBe(true);
    expect(isCancellation(await pending)).toBe(true);
    vi.useFakeTimers();
    release(
      Response.json({
        id: 1,
        username: "old-account",
        displayName: "Old account",
        role: "user",
      }),
    );
    await vi.advanceTimersByTimeAsync(0);
    vi.useRealTimers();

    expect(queryClient.getQueryData(["session", "me"])).toBeUndefined();
    expect(queryClient.getQueryData(["credential-details", 7])).toBeUndefined();
    expect(queryClient.getQueryData(["public", "config"])).toEqual({
      instanceName: "Public instance",
    });
    expect(notices).not.toHaveBeenCalled();
  });

  it("drops management reads with the account that read them", async () => {
    // A delegated manager signing in to the tab next must not be shown the
    // administrator's application records (PHB-265).
    const { queryClient } = createClient();
    queryClient.setQueryData(["admin", "oidc-applications", "wiki"], {
      clientId: "wiki",
    });
    queryClient.setQueryData(["browser-accounts"], { limit: 10, accounts: [] });

    await clearSessionQueries(queryClient);

    expect(
      queryClient.getQueryData(["admin", "oidc-applications", "wiki"]),
    ).toBeUndefined();
    expect(queryClient.getQueryData(["browser-accounts"])).toEqual({
      limit: 10,
      accounts: [],
    });
  });

  it("suppresses cancelled query and mutation errors without clearing unrelated state", async () => {
    const { queryClient, notices } = createClient();
    fetchBoundary.mockRejectedValue(
      new DOMException("Cancelled", "AbortError"),
    );
    queryClient.setQueryData(["public", "config"], {
      instanceName: "Public instance",
    });
    await expect(
      queryClient.query(authStatusQueryOptions()),
    ).rejects.toMatchObject({ name: "AbortError" });
    const mutation = new MutationObserver(
      queryClient,
      logoutMutationOptions(queryClient),
    );
    await expect(mutation.mutate()).rejects.toMatchObject({
      name: "AbortError",
    });

    expect(notices).not.toHaveBeenCalled();
    expect(queryClient.getQueryData(["public", "config"])).toEqual({
      instanceName: "Public instance",
    });
  });

  it("reports a failed mutation once, without retry or treating sudo_required as logout", async () => {
    const { queryClient, notices } = createClient();
    await queryClient.query({
      ...sessionQueryOptions(),
      queryFn: async () => ({
        id: 3,
        username: "user",
        oidcSubject: "00000000-0000-4000-8000-000000000001",
        displayName: "User",
        role: "user",
        preferences: { appearance: { scheme: null, mode: null } },
      }),
    });
    fetchBoundary.mockResolvedValue(
      Response.json(
        { code: "sudo_required", requestId: "request-sudo" },
        { status: 401 },
      ),
    );
    const mutation = new MutationObserver(
      queryClient,
      renameCredentialMutationOptions(queryClient),
    );
    await expect(
      mutation.mutate({ id: 7, nickname: "Desk" }),
    ).rejects.toMatchObject({ code: "sudo_required" });

    expect(fetchBoundary).toHaveBeenCalledTimes(1);
    expect(notices).toHaveBeenCalledTimes(1);
    expect(queryClient.getQueryData(["session", "me"])).toMatchObject({
      id: 3,
    });
  });

  it("refreshes only credential queries after rename and clears protected cache after logout", async () => {
    const { queryClient } = createClient();
    let nickname = "Original";
    const credentials = {
      queryKey: ["session", "credentials"],
      staleTime: Infinity,
      meta: { requiresSession: true },
      queryFn: async () => [{ id: 7, nickname }],
    };
    await queryClient.query(credentials);
    const publicData = {
      queryKey: ["public", "auth-status"],
      staleTime: Infinity,
      queryFn: async () => ({ bootstrapped: true }),
    };
    await queryClient.query(publicData);
    fetchBoundary.mockImplementation(
      async () => new Response(null, { status: 204 }),
    );
    nickname = "Renamed";

    const rename = new MutationObserver(
      queryClient,
      renameCredentialMutationOptions(queryClient),
    );
    await rename.mutate({ id: 7, nickname });
    expect(await queryClient.query(credentials)).toEqual([
      { id: 7, nickname: "Renamed" },
    ]);
    expect(
      await queryClient.query({
        ...publicData,
        queryFn: async () => ({ bootstrapped: false }),
      }),
    ).toEqual({ bootstrapped: true });

    const logout = new MutationObserver(
      queryClient,
      logoutMutationOptions(queryClient),
    );
    await logout.mutate();
    expect(queryClient.getQueryData(credentials.queryKey)).toBeUndefined();
    expect(queryClient.getQueryData(publicData.queryKey)).toEqual({
      bootstrapped: true,
    });
  });
});

describe("profile updates", () => {
  it("replaces the session cache with what the server returned, without a second identity source", async () => {
    const { queryClient } = createClient();
    const before = {
      id: 1,
      username: "alice",
      oidcSubject: "00000000-0000-4000-8000-000000000001",
      displayName: "Alice",
      role: "user",
      preferences: { appearance: { scheme: null, mode: null } },
    };
    queryClient.setQueryData(sessionQueryOptions().queryKey, before);

    const after = { ...before, displayName: "Alice Renamed" };
    fetchBoundary.mockResolvedValueOnce(Response.json(after));

    const update = new MutationObserver(
      queryClient,
      updateProfileMutationOptions(queryClient),
    );
    await update.mutate({ displayName: "Alice Renamed" });

    // The sidebar and every page head read this key; a refetch would leave the
    // old name on screen until it came back.
    expect(queryClient.getQueryData(sessionQueryOptions().queryKey)).toEqual(
      after,
    );
    // The write goes only to the profile endpoint: there is no second copy of
    // the display name to keep in step.
    expect(
      fetchBoundary.mock.calls.map(
        ([request]) => new URL(request.url).pathname,
      ),
    ).toEqual(["/api/prohibitorum/me"]);
  });
});

describe("latest connection test", () => {
  it("reads the provider's remembered outcome and keeps a failure out of the toasts", async () => {
    const { queryClient, notices } = createClient();
    fetchBoundary.mockResolvedValueOnce(Response.json({ latest: null }));
    const options = latestConnectionTestQueryOptions("corp");
    expect(await queryClient.query(options)).toEqual({ latest: null });
    expect(new URL(fetchBoundary.mock.calls[0]?.[0].url ?? "").pathname).toBe(
      "/api/prohibitorum/identity-providers/corp/tests/latest",
    );

    fetchBoundary.mockResolvedValueOnce(
      Response.json({ code: "server_error", requestId: "r" }, { status: 500 }),
    );
    await expect(
      queryClient.query(latestConnectionTestQueryOptions("other")),
    ).rejects.toMatchObject({ status: 500 });
    expect(notices).not.toHaveBeenCalled();
  });
});

describe("group matches", () => {
  it("keeps a rule's matches fresh and does not re-ask on window focus", () => {
    const options = groupMatchesListOptions(3, {
      version: 1,
      condition: { fact: "login_method", method: "passkey" },
    });
    expect(options.staleTime).toBeGreaterThanOrEqual(30_000);
    expect(options.refetchOnWindowFocus).toBe(false);
  });
});
