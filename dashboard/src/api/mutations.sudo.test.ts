import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  addAccountEmailMutationOptions,
  createInvitationMutationOptions,
  deleteAccountEmailMutationOptions,
  deleteCredentialMutationOptions,
  deleteSamlAppMutationOptions,
  revealInvitationLinksMutationOptions,
  revokeTokenMutationOptions,
  setAccountEmailPrimaryMutationOptions,
  type UpdateAccountInput,
  updateAccountMutationOptions,
  updateIdentityProviderMutationOptions,
  verifyAccountEmailMutationOptions,
} from "@/api/mutations";
import {
  configureSudo,
  resetSudo,
  type SudoRequest,
  sudoMethodsQueryOptions,
} from "@/api/sudo";
import { sudoReason } from "@/api/sudo-reasons";
import { createQueryClient } from "@/app/query-client";

const fetchBoundary = vi.fn<(request: Request) => Promise<Response>>();
const queryClient = createQueryClient(() => undefined);
let prompts: SudoRequest[];

/** Every request the mutation sent, as `METHOD path`. */
function sent(): string[] {
  return fetchBoundary.mock.calls.map(
    ([request]) => `${request.method} ${new URL(request.url).pathname}`,
  );
}

beforeEach(() => {
  prompts = [];
  fetchBoundary.mockReset();
  vi.stubGlobal("fetch", fetchBoundary);
  // The window is closed, so a guarded write opens the prompt before it sends
  // anything.
  queryClient.setQueryData(sudoMethodsQueryOptions().queryKey, {
    methods: ["password_totp"],
    fresh: false,
  });
  configureSudo({
    queryClient,
    set: (request) => {
      if (request) prompts.push(request);
    },
    setFresh: () => undefined,
    getFresh: () => false,
  });
});

afterEach(() => {
  resetSudo();
  queryClient.clear();
  vi.unstubAllGlobals();
});

describe("writes that ask for sudo", () => {
  it.each([
    {
      name: "removing a passkey",
      run: () =>
        deleteCredentialMutationOptions(queryClient).mutationFn?.(
          4,
          undefined as never,
        ),
      reason: sudoReason.deletePasskey,
    },
    {
      name: "revoking an access token",
      run: () =>
        revokeTokenMutationOptions(queryClient).mutationFn?.(
          4,
          undefined as never,
        ),
      reason: sudoReason.revokeToken,
    },
    {
      name: "deleting a SAML application",
      run: () =>
        deleteSamlAppMutationOptions(queryClient).mutationFn?.(
          4,
          undefined as never,
        ),
      reason: sudoReason.deleteApplication,
    },
    {
      name: "saving an identity provider",
      run: () =>
        updateIdentityProviderMutationOptions(queryClient).mutationFn?.(
          { slug: "corp", body: {} as never },
          undefined as never,
        ),
      reason: sudoReason.updateIdentityProvider,
    },
    {
      name: "confirming an account's address as verified",
      run: () =>
        verifyAccountEmailMutationOptions(queryClient).mutationFn?.(
          { id: 7, emailId: 2 },
          undefined as never,
        ),
      reason: sudoReason.confirmAccountEmail,
    },
    {
      name: "making an account's address primary",
      run: () =>
        setAccountEmailPrimaryMutationOptions(queryClient).mutationFn?.(
          { id: 7, emailId: 2 },
          undefined as never,
        ),
      reason: sudoReason.setAccountEmailPrimary,
    },
    {
      name: "adding a verified address to an account",
      run: () =>
        addAccountEmailMutationOptions(queryClient).mutationFn?.(
          { id: 7, address: "a@example.test", verified: true },
          undefined as never,
        ),
      reason: sudoReason.addVerifiedAccountEmail,
    },
    {
      name: "adding a primary address to an account",
      run: () =>
        addAccountEmailMutationOptions(queryClient).mutationFn?.(
          { id: 7, address: "a@example.test", primary: true },
          undefined as never,
        ),
      reason: sudoReason.addVerifiedAccountEmail,
    },
    {
      name: "removing a verified address from an account",
      run: () =>
        deleteAccountEmailMutationOptions(queryClient).mutationFn?.(
          { id: 7, emailId: 2, verified: true },
          undefined as never,
        ),
      reason: sudoReason.removeVerifiedAccountEmail,
    },
    {
      name: "inviting an administrator",
      run: () =>
        createInvitationMutationOptions(queryClient).mutationFn?.(
          { role: "admin", groupIds: [] },
          undefined as never,
        ),
      reason: sudoReason.inviteAdmin,
    },
    {
      name: "showing administrator invitation links",
      run: () =>
        revealInvitationLinksMutationOptions(queryClient).mutationFn?.(
          undefined,
          undefined as never,
        ),
      reason: sudoReason.viewAdminInvitationLinks,
    },
  ])(
    "prompts before $name while the window is closed",
    async ({ run, reason }) => {
      void run();

      await vi.waitFor(() => expect(prompts).toHaveLength(1));
      expect(prompts[0]?.reason).toBe(reason);
      expect(sent()).toEqual([]);
    },
  );
});

describe("saving an account", () => {
  const body = (role: "user" | "admin"): UpdateAccountInput => ({
    displayName: "Managed Account",
    disabled: false,
    role,
  });

  it("saves a profile edit without prompting", async () => {
    fetchBoundary.mockResolvedValue(
      Response.json({ id: 7, displayName: "Managed Account", role: "user" }),
    );

    await updateAccountMutationOptions(queryClient).mutationFn?.(
      { id: 7, body: body("user"), previousRole: "user" },
      undefined as never,
    );

    expect(prompts).toEqual([]);
    expect(sent()).toEqual(["PUT /api/prohibitorum/accounts/7"]);
  });

  it("prompts before a change of role", async () => {
    void updateAccountMutationOptions(queryClient).mutationFn?.(
      { id: 7, body: body("admin"), previousRole: "user" },
      undefined as never,
    );

    await vi.waitFor(() => expect(prompts).toHaveLength(1));
    expect(prompts[0]?.reason).toBe(sudoReason.changeAccountRole);
    expect(sent()).toEqual([]);
  });
});

describe("writes that leave sudo alone", () => {
  it("adds an unverified address to an account without prompting", async () => {
    fetchBoundary.mockResolvedValue(
      Response.json({ id: 3, address: "a@example.test", verified: false }),
    );

    await addAccountEmailMutationOptions(queryClient).mutationFn?.(
      { id: 7, address: "a@example.test" },
      undefined as never,
    );

    expect(prompts).toEqual([]);
    expect(sent()).toEqual(["POST /api/prohibitorum/accounts/7/emails"]);
  });

  it("removes an unverified address from an account without prompting", async () => {
    fetchBoundary.mockResolvedValue(new Response(null, { status: 204 }));

    await deleteAccountEmailMutationOptions(queryClient).mutationFn?.(
      { id: 7, emailId: 2, verified: false },
      undefined as never,
    );

    expect(prompts).toEqual([]);
    expect(sent()).toEqual(["DELETE /api/prohibitorum/accounts/7/emails/2"]);
  });

  it("creates an ordinary invitation without prompting", async () => {
    fetchBoundary.mockResolvedValue(
      Response.json({
        token: "tok",
        url: "https://test/enroll/tok",
        expiresAt: "2026-01-01T00:00:00Z",
      }),
    );

    await createInvitationMutationOptions(queryClient).mutationFn?.(
      { role: "user", groupIds: [] },
      undefined as never,
    );

    expect(prompts).toEqual([]);
    expect(sent()).toEqual(["POST /api/prohibitorum/invitations"]);
  });
});
