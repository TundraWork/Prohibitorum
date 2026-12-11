import type { MessageDescriptor } from "@lingui/core";
import { I18nProvider } from "@lingui/react";
import { type QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from "@tanstack/react-router";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent, { type UserEvent } from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { components } from "@/api/generated/schema";
import { configureSudo, resetSudo } from "@/api/sudo";
import { createQueryClient } from "@/app/query-client";
import { searchSerialization } from "@/app/search-params";
import { i18n } from "@/i18n";
import { TokensPanel } from "@/pages/security/TokensPanel";
import { publicConfigFixture } from "@/test/public-config";

type Session = components["schemas"]["SessionView"];
type App = components["schemas"]["TokenApp"];
type Token = components["schemas"]["PersonalAccessTokenView"];

const fetchBoundary = vi.fn<(request: Request) => Promise<Response>>();
const notifySuccess = vi.fn<(message: MessageDescriptor) => void>();
const notifyError = vi.fn<(error: unknown) => void>();
let queryClient: QueryClient;

const plaintext = `prohibitorum_pat_${"A".repeat(43)}`;

beforeEach(() => {
  i18n.activate("en");
  fetchBoundary.mockReset();
  notifySuccess.mockReset();
  notifyError.mockReset();
  vi.stubGlobal("fetch", fetchBoundary);
  queryClient = createQueryClient(notifyError, notifySuccess);
  // The root route loads /config before any page; the reveal names its file from it.
  queryClient.setQueryData(["public", "config"], publicConfigFixture());
  configureSudo({
    queryClient,
    set: () => {},
    setFresh: () => {},
    getFresh: () => true,
  });
});

afterEach(() => {
  resetSudo();
  queryClient.clear();
  vi.unstubAllGlobals();
});

function mount({
  apps = [{ clientId: "wiki", displayName: "Wiki", kind: "forward_auth" }],
  role = "user",
  tokens = [],
  createFailure,
  failRead,
}: {
  apps?: App[];
  role?: Session["role"];
  tokens?: Token[];
  /** Answers the create request instead of making a token. */
  createFailure?: Response;
  /** Paths whose read answers with a server error. */
  failRead?: string[];
} = {}) {
  const session: Session = {
    id: 1,
    username: "alice",
    oidcSubject: "00000000-0000-4000-8000-000000000001",
    displayName: "Alice",
    role,
    preferences: { appearance: { scheme: null, mode: null } },
  };
  fetchBoundary.mockImplementation(async (request) => {
    const path = new URL(request.url).pathname;
    if (failRead?.some((suffix) => path.endsWith(suffix))) {
      return new Response(null, { status: 500 });
    }
    if (path.endsWith("/me")) return Response.json(session);
    if (path.endsWith("/me/token-apps")) return Response.json(apps);
    if (path.endsWith("/me/sudo/methods")) {
      return Response.json({ methods: ["password_totp"], fresh: true });
    }
    if (path.endsWith("/me/tokens") && request.method === "POST") {
      if (createFailure) return createFailure;
      return Response.json({
        token: plaintext,
        pat: {
          id: 1,
          name: "CI",
          tokenHint: "prohibitorum_pat_…AAAA",
          access: "sudo",
          apps: [],
          createdAt: new Date().toISOString(),
        },
      });
    }
    if (path.endsWith("/me/tokens")) return Response.json(tokens);
    return new Response(null, { status: 204 });
  });
  // The reveal guards against leaving with the token unsaved, and that guard
  // is the router's, so the panel needs one mounted.
  const root = createRootRoute({ component: Outlet });
  const security = createRoute({
    getParentRoute: () => root,
    path: "/",
    component: TokensPanel,
  });
  const router = createRouter({
    ...searchSerialization,
    routeTree: root.addChildren([security]),
    history: createMemoryHistory({ initialEntries: ["/"] }),
  });
  render(
    <I18nProvider i18n={i18n}>
      <QueryClientProvider client={queryClient}>
        <RouterProvider router={router} />
      </QueryClientProvider>
    </I18nProvider>,
  );
}

function creates() {
  return fetchBoundary.mock.calls
    .map(([request]) => request)
    .filter(
      (request) =>
        request.method === "POST" &&
        new URL(request.url).pathname.endsWith("/me/tokens"),
    );
}

async function openDialog(user: UserEvent) {
  await user.click(
    await screen.findByRole("button", { name: "Create a token" }),
  );
  return screen.findByRole("dialog", { name: "New access token" });
}

describe("creating an access token", () => {
  it("confirms a sudo token before sending it", async () => {
    const user = userEvent.setup();
    mount();
    const dialog = await openDialog(user);
    await user.type(within(dialog).getByLabelText("Name"), "CI");
    await user.click(
      within(dialog).getByRole("radio", {
        name: "Full access without verifying your identity",
      }),
    );
    await user.click(
      within(dialog).getByRole("button", { name: "Create token" }),
    );

    const confirm = await screen.findByRole("alertdialog", {
      name: "Create a token that skips verifying your identity?",
    });
    expect(creates()).toHaveLength(0);

    // Cancelling leaves the form as it was, unsent.
    await user.click(within(confirm).getByRole("button", { name: "Cancel" }));
    await waitFor(() =>
      expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument(),
    );
    expect(creates()).toHaveLength(0);
    expect(within(dialog).getByLabelText("Name")).toHaveValue("CI");

    await user.click(
      within(dialog).getByRole("button", { name: "Create token" }),
    );
    const again = await screen.findByRole("alertdialog");
    await user.click(
      within(again).getByRole("button", { name: "Create token" }),
    );

    const reveal = await screen.findByRole("dialog", {
      name: "Copy your new access token",
    });
    expect(creates()).toHaveLength(1);
    expect(await creates()[0]?.json()).toEqual({ name: "CI", access: "sudo" });
    const well = within(reveal).getByRole("figure");
    expect(well.querySelector("figcaption")).toHaveTextContent(
      /^New access token$/,
    );
    expect(well.querySelector("p")?.textContent).toBe(plaintext);
    expect(
      within(reveal).queryByRole("button", { name: /download/i }),
    ).not.toBeInTheDocument();
    expect(
      within(reveal).getByText(
        "Send the token in the X-Prohibitorum-PAT request header.",
      ),
    ).toBeInTheDocument();
    expect(reveal).toContainElement(document.activeElement as HTMLElement);
  });

  it("offers OIDC and forward-auth applications, each with its type", async () => {
    const user = userEvent.setup();
    mount({
      apps: [
        { clientId: "mojo", displayName: "Mojo", kind: "oidc" },
        { clientId: "wiki", displayName: "Wiki", kind: "forward_auth" },
      ],
    });
    const dialog = await openDialog(user);
    await user.type(within(dialog).getByLabelText("Name"), "CI");
    await user.click(
      within(dialog).getByRole("radio", { name: "Applications you choose" }),
    );
    const group = within(dialog).getByRole("group", { name: "Applications" });
    const mojo = within(group).getByRole("checkbox", { name: /Mojo/ });
    const wiki = within(group).getByRole("checkbox", { name: /Wiki/ });
    expect(mojo).toHaveAccessibleName(/OIDC/);
    expect(wiki).toHaveAccessibleName(/Forward auth/);

    // The capsule sits inside the label, so pressing it chooses the app.
    await user.click(within(group).getByText("OIDC"));
    expect(mojo).toBeChecked();

    await user.click(
      within(dialog).getByRole("button", { name: "Create token" }),
    );
    await waitFor(() => expect(creates()).toHaveLength(1));
    expect(await creates()[0]?.json()).toMatchObject({
      access: "selected_apps",
      appClientIds: ["mojo"],
    });
  });

  it("marks the application list when none is chosen", async () => {
    const user = userEvent.setup();
    mount();
    const dialog = await openDialog(user);
    await user.click(
      within(dialog).getByRole("radio", { name: "Applications you choose" }),
    );
    await user.click(
      within(dialog).getByRole("button", { name: "Create token" }),
    );

    const group = within(dialog).getByRole("group", { name: "Applications" });
    expect(
      await within(group).findByText(
        "Select at least one application, or choose a different access level.",
      ),
    ).toBeInTheDocument();
    expect(
      within(group).getByRole("checkbox", { name: /^Wiki/ }),
    ).toHaveAttribute("aria-invalid", "true");
    // Both fields say what is missing at once, not one per attempt.
    expect(
      within(dialog).getByText("Enter a name for the token."),
    ).toBeInTheDocument();
    expect(creates()).toHaveLength(0);

    await user.click(within(group).getByRole("checkbox", { name: /^Wiki/ }));
    expect(
      within(group).queryByText(
        "Select at least one application, or choose a different access level.",
      ),
    ).not.toBeInTheDocument();
  });

  it("rules out chosen applications when there are none to choose", async () => {
    const user = userEvent.setup();
    mount({ apps: [] });
    const dialog = await openDialog(user);
    const radio = within(dialog).getByRole("radio", {
      name: "Applications you choose",
    });
    await waitFor(() => expect(radio).toHaveAttribute("aria-disabled", "true"));
    expect(
      within(dialog).getByText("No applications are available to choose from."),
    ).toBeInTheDocument();
  });

  it("says what full access covers for an administrator", async () => {
    const user = userEvent.setup();
    mount({ role: "admin" });
    const dialog = await openDialog(user);
    expect(
      await within(dialog).findByText(
        "Access to applications, your account and what you manage as an administrator, except actions that require verifying your identity.",
      ),
    ).toBeInTheDocument();
  });

  it("selects a level from its description as well as its name", async () => {
    const user = userEvent.setup();
    mount();
    const dialog = await openDialog(user);
    await user.click(
      within(dialog).getByText(
        "Access to applications and your account, except actions that require verifying your identity.",
      ),
    );
    expect(
      within(dialog).getByRole("radio", { name: "Full access" }),
    ).toBeChecked();
  });

  it("starts from a blank form after Cancel", async () => {
    const user = userEvent.setup();
    mount();
    let dialog = await openDialog(user);
    await user.type(within(dialog).getByLabelText("Name"), "CI");
    await user.click(
      within(dialog).getByRole("radio", { name: "Full access" }),
    );
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() =>
      expect(screen.queryByRole("dialog")).not.toBeInTheDocument(),
    );

    dialog = await openDialog(user);
    expect(within(dialog).getByLabelText("Name")).toHaveValue("");
    expect(
      within(dialog).getByRole("radio", {
        name: "Every application you can use",
      }),
    ).toBeChecked();
  });
});

describe("the access levels", () => {
  it("offers four radios, each carrying its description", async () => {
    const user = userEvent.setup();
    mount();
    const dialog = await openDialog(user);

    const radios = within(dialog).getAllByRole("radio");
    expect(radios).toHaveLength(4);
    expect(radios[0]).toHaveAccessibleName("Applications you choose");
    expect(radios[0]).toHaveAccessibleDescription(
      "Can be used only with the selected applications.",
    );
    expect(radios[3]).toHaveAccessibleName(
      "Full access without verifying your identity",
    );
    expect(radios[3]).toHaveAccessibleDescription(
      "All actions, including changing how you sign in, without verifying your identity.",
    );
  });

  it("shows the application checklist only under the level that uses it", async () => {
    const user = userEvent.setup();
    mount({
      apps: [
        { clientId: "wiki", displayName: "Wiki", kind: "forward_auth" },
        { clientId: "grafana", displayName: "Grafana", kind: "forward_auth" },
      ],
    });
    const dialog = await openDialog(user);
    expect(
      within(dialog).queryByRole("group", { name: "Applications" }),
    ).not.toBeInTheDocument();

    await user.click(
      within(dialog).getByRole("radio", { name: "Applications you choose" }),
    );
    const group = await within(dialog).findByRole("group", {
      name: "Applications",
    });
    expect(within(group).getAllByRole("checkbox")).toHaveLength(2);

    await user.click(
      within(dialog).getByRole("radio", { name: "Full access" }),
    );
    expect(
      within(dialog).queryByRole("group", { name: "Applications" }),
    ).not.toBeInTheDocument();
  });

  it("sends only the applications that were ticked", async () => {
    const user = userEvent.setup();
    mount({
      apps: [
        { clientId: "wiki", displayName: "Wiki", kind: "forward_auth" },
        { clientId: "grafana", displayName: "Grafana", kind: "forward_auth" },
      ],
    });
    const dialog = await openDialog(user);
    await user.click(
      within(dialog).getByRole("radio", { name: "Applications you choose" }),
    );
    const group = await within(dialog).findByRole("group", {
      name: "Applications",
    });
    await user.click(within(group).getByRole("checkbox", { name: /^Grafana/ }));
    await user.type(within(dialog).getByLabelText("Name"), "Dash");
    await user.click(
      within(dialog).getByRole("button", { name: "Create token" }),
    );

    await screen.findByRole("dialog", { name: "Copy your new access token" });
    expect(await creates()[0]?.json()).toEqual({
      name: "Dash",
      access: "selected_apps",
      appClientIds: ["grafana"],
    });
  });

  it("turns the submit destructive for the level that skips the identity check", async () => {
    const user = userEvent.setup();
    mount();
    const dialog = await openDialog(user);
    const submit = within(dialog).getByRole("button", { name: "Create token" });
    expect(submit).toHaveAttribute("data-variant", "default");

    await user.click(
      within(dialog).getByRole("radio", {
        name: "Full access without verifying your identity",
      }),
    );
    expect(submit).toHaveAttribute("data-variant", "destructive");

    await user.click(
      within(dialog).getByRole("radio", { name: "Full access" }),
    );
    expect(submit).toHaveAttribute("data-variant", "default");
  });
});

describe("the lifetime and a refused create", () => {
  it("sends the chosen lifetime in days", async () => {
    const user = userEvent.setup();
    mount();
    const dialog = await openDialog(user);
    await user.type(within(dialog).getByLabelText("Name"), "CI");
    await user.click(
      within(dialog).getByRole("combobox", { name: "Expires after" }),
    );
    await user.click(await screen.findByRole("option", { name: "90 days" }));
    await user.click(
      within(dialog).getByRole("button", { name: "Create token" }),
    );

    await screen.findByRole("dialog", { name: "Copy your new access token" });
    expect(await creates()[0]?.json()).toEqual({
      name: "CI",
      access: "all_apps",
      expiresInDays: 90,
    });
  });

  it("reports a refusal once, in the form, and keeps the dialog open", async () => {
    const user = userEvent.setup();
    mount({
      createFailure: Response.json(
        { code: "rate_limited", requestId: "r1" },
        { status: 429 },
      ),
    });
    const dialog = await openDialog(user);
    await user.type(within(dialog).getByLabelText("Name"), "CI");
    await user.click(
      within(dialog).getByRole("button", { name: "Create token" }),
    );

    expect(
      await within(dialog).findByText("Too many requests. Wait a moment."),
    ).toBeVisible();
    expect(screen.getAllByRole("alert")).toHaveLength(1);
    expect(notifyError).not.toHaveBeenCalled();
    expect(within(dialog).getByLabelText("Name")).toHaveValue("CI");
  });
});

const base: Token = {
  id: 7,
  name: "CI deploy",
  tokenHint: "prohibitorum_pat_…a1b2",
  access: "sudo",
  apps: [],
  createdAt: new Date().toISOString(),
};
const daysFromNow = (days: number) =>
  new Date(Date.now() + days * 86_400_000).toISOString();

async function rows() {
  const list = await screen.findByRole("list", { name: "Access tokens" });
  return within(list).getAllByRole("listitem");
}

describe("the token list", () => {
  it("names the token on its revoke button and marks a sudo token", async () => {
    mount({ tokens: [base] });

    const [row] = (await rows()) as [HTMLElement];
    expect(
      within(row).getByRole("button", { name: "Revoke CI deploy" }),
    ).toBeInTheDocument();
    // The hint is the server's own display string, drawn as it comes.
    expect(row).toHaveTextContent("prohibitorum_pat_…a1b2");
    expect(row).toHaveTextContent("Skips verifying your identity");
    expect(row).toHaveTextContent("Full access");
  });

  it("says when a token was last used, or that it has not been", async () => {
    mount({
      tokens: [
        {
          ...base,
          id: 1,
          name: "Used",
          access: "full",
          lastUsedAt: new Date(Date.now() - 2 * 3_600_000).toISOString(),
        },
        { ...base, id: 2, name: "Fresh", access: "full" },
      ],
    });

    const [used, fresh] = (await rows()) as [HTMLElement, HTMLElement];
    expect(used).toHaveTextContent("Last used 2 hours ago");
    expect(fresh).toHaveTextContent("Not used yet");
  });

  it("says when a token expires, or that it never does", async () => {
    mount({
      tokens: [
        {
          ...base,
          id: 1,
          name: "Dated",
          access: "full",
          expiresAt: daysFromNow(40),
        },
        { ...base, id: 2, name: "Open", access: "all_apps" },
      ],
    });

    const [dated, open] = (await rows()) as [HTMLElement, HTMLElement];
    expect(dated.querySelector("[data-slot='item-meta']")).toHaveTextContent(
      /^Expires /,
    );
    expect(open.querySelector("[data-slot='item-meta']")).toHaveTextContent(
      "Never expires",
    );
    expect(
      within(dated).queryByText("Skips verifying your identity"),
    ).toBeNull();
  });

  it("marks a token whose expiry has passed", async () => {
    mount({
      tokens: [{ ...base, access: "full", expiresAt: daysFromNow(-2) }],
    });

    const [row] = (await rows()) as [HTMLElement];
    expect(within(row).getByText("Expired")).toHaveAttribute(
      "data-slot",
      "badge",
    );
  });

  it("shows an empty state when there are no tokens", async () => {
    mount();

    expect(await screen.findByText("No access tokens yet")).toBeVisible();
    expect(
      screen.queryByRole("list", { name: "Access tokens" }),
    ).not.toBeInTheDocument();
  });

  it("keeps the heading and its description around the list", async () => {
    mount({ tokens: [base] });

    await rows();
    expect(
      screen.getByRole("heading", { name: "Access tokens" }),
    ).toBeVisible();
    expect(
      screen.getByText(
        "Create tokens that let scripts and tools act as you. Each token is shown only once, when you create it.",
      ),
    ).toBeVisible();
  });

  it("asks before revoking, then sends the revoke", async () => {
    const user = userEvent.setup();
    mount({ tokens: [base] });

    const [row] = (await rows()) as [HTMLElement];
    await user.click(
      within(row).getByRole("button", { name: "Revoke CI deploy" }),
    );
    const dialog = await screen.findByRole("alertdialog", {
      name: "Revoke this token?",
    });
    const revokes = () =>
      fetchBoundary.mock.calls.filter(
        ([r]) =>
          r.method === "POST" &&
          new URL(r.url).pathname.endsWith("/me/tokens/revoke"),
      );
    expect(revokes()).toHaveLength(0);

    await user.click(within(dialog).getByRole("button", { name: "Revoke" }));
    await waitFor(() => expect(revokes()).toHaveLength(1));
    expect(await revokes()[0]?.[0].json()).toEqual({ id: 7 });
  });
});

describe("the token list read", () => {
  it("reports a failed read once, in the section, with no false empty state", async () => {
    mount({ failRead: ["/me/tokens"] });

    expect(
      await screen.findByRole("button", { name: "Try again" }),
    ).toBeVisible();
    expect(screen.getAllByRole("alert")).toHaveLength(1);
    expect(screen.queryByText("No access tokens yet")).not.toBeInTheDocument();
    expect(notifyError).not.toHaveBeenCalled();
  });

  it("says the applications could not be loaded instead of claiming there are none", async () => {
    const user = userEvent.setup();
    mount({ failRead: ["/me/token-apps"] });
    const dialog = await openDialog(user);

    expect(
      await within(dialog).findByText(
        "Could not load your applications. Close this dialog and open it again.",
      ),
    ).toBeVisible();
    expect(
      within(dialog).queryByText(
        "No applications are available to choose from.",
      ),
    ).not.toBeInTheDocument();
    expect(notifyError).not.toHaveBeenCalled();
  });

  it("gives focus back to the button that opened the dialog on Cancel and on Escape", async () => {
    const user = userEvent.setup();
    mount();
    const opener = await screen.findByRole("button", {
      name: "Create a token",
    });

    const dialog = await openDialog(user);
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(opener).toHaveFocus());

    await openDialog(user);
    await user.keyboard("{Escape}");
    await waitFor(() => expect(opener).toHaveFocus());
  });
});
