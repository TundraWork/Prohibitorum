import { beforeEach, describe, expect, it } from "vitest";
import { isValidRecoveryCode } from "@/api/auth";
import { readEnrollmentPreview } from "@/api/enrollment";
import { readFederationFlow } from "@/api/federation";
import type { components } from "@/api/generated/schema";
import type {
  DiagnosticResultView,
  LatestConnectionTestResponse,
} from "@/api/raw-admin-paths";
import type {
  ConsentRequest,
  DevicePairing,
  FederationConfirm,
  PairingStart,
  PairingStatus,
  PublicConfig,
  SamlConsentRequest,
  Wallpaper,
} from "@/api/raw-paths";
import {
  buildMockReply,
  type MockReply,
  resetMockEmails,
} from "@/devtools/mock/fixtures";
import {
  defaultMockConfig,
  type MockConfig,
  mockListMax,
  mockPageSize,
} from "@/devtools/mock/model";

type SessionListItem = components["schemas"]["SessionListItem"];
type Session = components["schemas"]["SessionView"];

function config(overrides: (draft: MockConfig) => void = () => {}): MockConfig {
  const draft = structuredClone(defaultMockConfig);
  overrides(draft);
  return draft;
}

/** The default config with the write switch on. */
function writes(): MockConfig {
  return config((draft) => {
    draft.writes = true;
  });
}

/**
 * One request, as the client sends it. A `{placeholder}` in the schema path is
 * replaced by the matching body field, because that is what openapi-fetch does
 * before the request leaves: the fixture reads an id from the URL, never from
 * the template it was registered under.
 */
function call(
  method: string,
  schemaPath: string,
  current: MockConfig = config(),
  body?: unknown,
): MockReply | undefined {
  const path = schemaPath.replace(/\{(\w+)\}/g, (_, key: string) =>
    String((body as Record<string, unknown> | undefined)?.[key] ?? key),
  );
  return buildMockReply(
    { method, schemaPath, url: `http://localhost${path}`, body },
    current,
  );
}

function read(
  schemaPath: string,
  current: MockConfig = config(),
  url = `http://localhost${schemaPath}`,
): MockReply | undefined {
  return buildMockReply({ method: "GET", schemaPath, url }, current);
}

/** The config as a reply's effect leaves it, which is what the next read sees. */
function applied(
  reply: MockReply | undefined,
  current: MockConfig,
): MockConfig {
  const draft = structuredClone(current);
  reply?.effect?.(draft);
  return draft;
}

function bodyOf(reply: MockReply | undefined): unknown {
  if (reply?.kind !== "json")
    throw new Error(`not a JSON reply: ${reply?.kind}`);
  return reply.body;
}

describe("mock replies", () => {
  it("answers protected reads with no_session while the panel is signed out", () => {
    for (const path of [
      "/api/prohibitorum/me",
      "/api/prohibitorum/me/credentials",
      "/api/prohibitorum/me/factors",
      "/api/prohibitorum/me/sessions",
      "/api/prohibitorum/me/sudo/methods",
    ]) {
      expect(
        read(
          path,
          config((draft) => {
            draft.session.signedIn = false;
          }),
        ),
      ).toEqual({
        kind: "error",
        status: 401,
        code: "no_session",
      });
    }
  });

  it("serves the public reads regardless of the session", () => {
    const signedOut = config((draft) => {
      draft.session.signedIn = false;
      draft.instance.maintenance = true;
    });
    expect(bodyOf(read("/api/prohibitorum/config", signedOut))).toMatchObject({
      maintenanceMode: true,
    });
    expect(
      bodyOf(read("/api/prohibitorum/auth/federation", signedOut)),
    ).toBeInstanceOf(Array);
  });

  it("takes the account's name from the panel", () => {
    const current = config((draft) => {
      draft.session.displayName = "Ada";
      draft.session.username = "ada";
    });
    expect(bodyOf(read("/api/prohibitorum/me", current))).toMatchObject({
      displayName: "Ada",
      username: "ada",
    });
  });

  it("derives the factor counts from the panel", () => {
    const current = config((draft) => {
      draft.factors.passkeys = 3;
      draft.factors.recoveryCodes = 4;
      draft.factors.passwordSet = false;
      draft.factors.totpEnrolled = false;
    });
    expect(bodyOf(read("/api/prohibitorum/me/factors", current))).toEqual({
      passkeyCount: 3,
      recoveryCodesRemaining: 4,
      passwordSet: false,
      totpEnrolled: false,
    });
    expect(
      bodyOf(read("/api/prohibitorum/me/credentials", current)),
    ).toHaveLength(3);
  });

  it("marks the first listed session as the current one", () => {
    const current = config((draft) => {
      draft.lists.sessions = 3;
    });
    const sessions = bodyOf(
      read("/api/prohibitorum/me/sessions", current),
    ) as Array<{
      isCurrent: boolean;
    }>;
    expect(sessions.map((session) => session.isCurrent)).toEqual([
      true,
      false,
      false,
    ]);
  });

  it("caps every list at the panel's maximum", () => {
    const current = config((draft) => {
      draft.lists.identities = mockListMax + 5;
      draft.lists.tokens = 0;
    });
    expect(
      bodyOf(read("/api/prohibitorum/me/identities", current)),
    ).toHaveLength(mockListMax);
    expect(bodyOf(read("/api/prohibitorum/me/tokens", current))).toEqual([]);
  });

  it("offers only the step-up methods the panel allows", () => {
    const current = config((draft) => {
      draft.sudo.webauthn = false;
      draft.sudo.fresh = false;
    });
    expect(bodyOf(read("/api/prohibitorum/me/sudo/methods", current))).toEqual({
      methods: ["password_totp"],
      fresh: false,
    });
  });

  it("echoes the code a device pairing lookup was asked for", () => {
    const reply = read(
      "/api/prohibitorum/me/devices/pair/lookup",
      config(),
      "http://localhost/api/prohibitorum/me/devices/pair/lookup?code=ABCD2345",
    );
    expect(bodyOf(reply)).toMatchObject({ displayCode: "ABCD2345" });
  });

  it("answers a pairing lookup as the panel sets it up", () => {
    const url =
      "http://localhost/api/prohibitorum/me/devices/pair/lookup?code=ABCD2345";
    const plain = bodyOf(
      read("/api/prohibitorum/me/devices/pair/lookup", config(), url),
    ) as DevicePairing;
    const sessions = bodyOf(
      read("/api/prohibitorum/me/sessions", config()),
    ) as SessionListItem[];
    const current = sessions.find((session) => session.isCurrent);
    expect(plain.alreadyBound).toBe(false);
    expect(plain.initiatorIp).not.toBe(current?.lastSeenIp);
    // A real User-Agent, so the console has something to read a name from.
    expect(plain.initiatorUa).toContain("Chrome/");
    const lifetime = Date.parse(plain.expiresAt) - Date.now();
    expect(lifetime).toBeGreaterThan(290_000);
    expect(lifetime).toBeLessThanOrEqual(300_000);

    const set = bodyOf(
      read(
        "/api/prohibitorum/me/devices/pair/lookup",
        config((draft) => {
          draft.pairing = {
            expiresInSeconds: 10,
            alreadyBound: true,
            sameNetwork: true,
          };
        }),
        url,
      ),
    ) as DevicePairing;
    expect(set.alreadyBound).toBe(true);
    expect(set.initiatorIp).toBe(current?.lastSeenIp);
    expect(Date.parse(set.expiresAt) - Date.now()).toBeLessThanOrEqual(10_000);
  });

  it("reports sessions from real browsers", () => {
    const sessions = bodyOf(
      read(
        "/api/prohibitorum/me/sessions",
        config((draft) => {
          draft.lists.sessions = 3;
        }),
      ),
    ) as SessionListItem[];
    expect(sessions.map((session) => session.userAgent)).toEqual([
      expect.stringContaining("Firefox/"),
      expect.stringContaining("iPhone"),
      expect.stringContaining("Windows NT"),
    ]);
  });

  it("lists the launcher's applications by name, in the shapes the page must hold", () => {
    const apps = bodyOf(
      read(
        "/api/prohibitorum/me/apps",
        config((draft) => {
          draft.launchpad.apps = 12;
        }),
      ),
    ) as {
      name: string;
      kind: string;
      launchUrl: string;
      iconUrl?: string;
      accentColor?: string;
    }[];
    expect(apps).toHaveLength(12);
    const names = apps.map((app) => app.name);
    expect(names).toEqual([...names].sort());
    expect(new Set(apps.map((app) => app.kind))).toEqual(
      new Set(["oidc", "saml", "forward_auth"]),
    );
    // A SAML application opens through this instance, by a relative address.
    expect(apps.find((app) => app.kind === "saml")?.launchUrl).toMatch(
      /^\/saml\/sso\/init\?sp=/,
    );
    // An uploaded icon comes with its accent; an application without one has neither.
    expect(apps.some((app) => app.iconUrl && app.accentColor)).toBe(true);
    expect(apps.some((app) => !app.iconUrl && !app.accentColor)).toBe(true);
  });

  it("answers the launcher's failure when asked to", () => {
    expect(
      read(
        "/api/prohibitorum/me/apps",
        config((draft) => {
          draft.launchpad.fail = true;
        }),
      ),
    ).toMatchObject({ kind: "error", status: 500 });
  });
});

describe("mocked management directory", () => {
  it("serves the account directory one cursor page at a time", () => {
    const current = config((draft) => {
      draft.admin.accounts = mockPageSize + 1;
    });
    const first = bodyOf(read("/api/prohibitorum/accounts", current)) as {
      items: unknown[];
      nextCursor: string;
    };
    expect(first.items).toHaveLength(mockPageSize);
    expect(first.nextCursor).toBe(String(mockPageSize));

    const second = bodyOf(
      read(
        "/api/prohibitorum/accounts",
        current,
        `http://localhost/api/prohibitorum/accounts?cursor=${first.nextCursor}`,
      ),
    ) as { items: unknown[]; nextCursor: string };
    expect(second.items).toHaveLength(1);
    expect(second.nextCursor).toBe("");
  });

  it("pages the application lists past the short lists' ceiling", () => {
    for (const [path, key] of [
      ["/api/prohibitorum/oidc-applications", "oidcApps"],
      ["/api/prohibitorum/saml-applications", "samlApps"],
      ["/api/prohibitorum/forward-auth-apps", "forwardAuthApps"],
    ] as const) {
      const current = config((draft) => {
        draft.admin[key] = 40;
      });
      let total = 0;
      let cursor = "";
      do {
        const page = bodyOf(
          read(
            path,
            current,
            `http://localhost${path}${cursor === "" ? "" : `?cursor=${cursor}`}`,
          ),
        ) as { items: unknown[]; nextCursor: string };
        total += page.items.length;
        cursor = page.nextCursor;
      } while (cursor !== "");
      expect(total).toBe(40);
      expect(total).toBeGreaterThan(mockListMax);
    }
  });

  it("answers a delegated manager only the applications they are assigned to", () => {
    const rows = (path: string, current: MockConfig) =>
      (bodyOf(read(path, current)) as { items: unknown[] }).items.length;
    const manager = config((draft) => {
      draft.session.role = "member";
      draft.admin.oidcApps = 4;
      draft.admin.samlApps = 4;
      draft.admin.forwardAuthApps = 4;
      draft.session.managedApps = { oidc: 2, saml: 1, forwardAuth: 0 };
    });
    expect(rows("/api/prohibitorum/oidc-applications", manager)).toBe(2);
    expect(rows("/api/prohibitorum/saml-applications", manager)).toBe(1);
    expect(rows("/api/prohibitorum/forward-auth-apps", manager)).toBe(0);

    const admin = config((draft) => {
      draft.admin.oidcApps = 4;
      draft.session.managedApps = { oidc: 2, saml: 1, forwardAuth: 0 };
    });
    expect(rows("/api/prohibitorum/oidc-applications", admin)).toBe(4);
  });

  it("searches the account directory by name before it pages", () => {
    const current = config((draft) => {
      draft.admin.accounts = mockPageSize * 2 + 12;
    });
    const found = bodyOf(
      read(
        "/api/prohibitorum/accounts",
        current,
        "http://localhost/api/prohibitorum/accounts?q=MOCK-USER-12",
      ),
    ) as { items: Array<{ id: number }>; nextCursor: string };
    expect(found.items.map((account) => account.id)).toEqual([12]);
    expect(found.nextCursor).toBe("");

    // The rows carry timestamps relative to now, so the pages are compared by
    // which accounts they hold.
    const page = (url: string) => {
      const body = bodyOf(read("/api/prohibitorum/accounts", current, url)) as {
        items: Array<{ id: number }>;
        nextCursor: string;
      };
      return [body.items.map((account) => account.id), body.nextCursor];
    };
    expect(page("http://localhost/api/prohibitorum/accounts?q=")).toEqual(
      page("http://localhost/api/prohibitorum/accounts"),
    );
  });

  it("lists accounts 2 and 3 as the managers of every kind of application", () => {
    for (const [schemaPath, url] of [
      [
        "/api/prohibitorum/oidc-applications/{clientId}/managers",
        "http://localhost/api/prohibitorum/oidc-applications/oidc-client-1/managers",
      ],
      [
        "/api/prohibitorum/forward-auth-apps/{clientId}/managers",
        "http://localhost/api/prohibitorum/forward-auth-apps/fa-client-1/managers",
      ],
      [
        "/api/prohibitorum/saml-applications/{id}/managers",
        "http://localhost/api/prohibitorum/saml-applications/1/managers",
      ],
    ] as const) {
      const managers = bodyOf(read(schemaPath, config(), url)) as Array<{
        id: number;
        username: string;
        assignedAt: string;
      }>;
      expect(managers.map((manager) => manager.id)).toEqual([2, 3]);
      expect(managers[0]?.username).toBe("mock-user-2");
      expect(Number.isNaN(Date.parse(managers[0]?.assignedAt ?? ""))).toBe(
        false,
      );
    }
  });

  it("sends a SAML application as many attributes as the panel says, under names that stay unique", () => {
    const url = "http://localhost/api/prohibitorum/saml-applications/1";
    const attributes = (count: number, id = 1) =>
      (
        bodyOf(
          read(
            "/api/prohibitorum/saml-applications/{id}",
            config((draft) => {
              draft.admin.samlAttributes = count;
            }),
            url.replace(/1$/, String(id)),
          ),
        ) as { attributeMap: Array<{ name: string }> }
      ).attributeMap;

    const twelve = attributes(12);
    expect(twelve).toHaveLength(12);
    expect(new Set(twelve.map((mapping) => mapping.name)).size).toBe(12);
    // Every third application keeps no map whatever the panel says.
    expect(attributes(12, 3)).toHaveLength(0);
    expect(attributes(0)).toHaveLength(0);
  });

  it("settles a metadata re-import with the application as it was", () => {
    const reply = buildMockReply(
      {
        method: "POST",
        schemaPath:
          "/api/prohibitorum/saml-applications/{id}/reingest-metadata",
        url: "http://localhost/api/prohibitorum/saml-applications/2/reingest-metadata",
        body: { metadataXml: "<EntityDescriptor/>" },
      },
      writes(),
    );
    expect((bodyOf(reply) as { id: number }).id).toBe(2);
  });

  it("signs the panel in as the account the directory lists first", () => {
    const current = config((draft) => {
      draft.session.username = "ada";
      draft.session.role = "member";
    });
    const page = bodyOf(read("/api/prohibitorum/accounts", current)) as {
      items: Array<{ username: string; role: string }>;
    };
    expect(page.items[0]).toMatchObject({ username: "ada", role: "user" });
  });

  it("lists plain accounts as user, or as the legacy member role on request", () => {
    const roles = (legacy: boolean) =>
      (
        bodyOf(
          read(
            "/api/prohibitorum/accounts/{id}",
            config((draft) => {
              draft.admin.legacyRoleAccounts = legacy;
            }),
            "http://localhost/api/prohibitorum/accounts/2",
          ),
        ) as { role: string }
      ).role;
    expect(roles(false)).toBe("user");
    expect(roles(true)).toBe("member");
  });

  it("refuses the account directory when the panel says it fails, and only then", () => {
    const path = "/api/prohibitorum/accounts";
    expect(
      read(
        path,
        config((draft) => {
          draft.admin.accountsFail = true;
        }),
      ),
    ).toMatchObject({ kind: "error", status: 500 });
    expect(read(path, config())).toMatchObject({ kind: "json" });
  });

  it("refuses only the later pages of the account directory when the panel says so", () => {
    const path = "/api/prohibitorum/accounts";
    const later = config((draft) => {
      draft.admin.accountsFailLater = true;
    });
    expect(read(path, later)).toMatchObject({ kind: "json" });
    expect(read(path, later, `http://localhost${path}?cursor=5`)).toMatchObject(
      { kind: "error", status: 500 },
    );
  });

  it("refuses the identity provider directory when the panel says it fails, and only then", () => {
    const path = "/api/prohibitorum/identity-providers";
    expect(
      read(
        path,
        config((draft) => {
          draft.admin.identityProvidersFail = true;
        }),
      ),
    ).toMatchObject({ kind: "error", status: 500 });
    expect(read(path, config())).toMatchObject({ kind: "json" });
  });

  it("answers an unknown account with not_found rather than a fabricated one", () => {
    const many = config((draft) => {
      draft.admin.accounts = 2;
    });
    expect(
      read(
        "/api/prohibitorum/accounts/{id}",
        many,
        "http://localhost/api/prohibitorum/accounts/99",
      ),
    ).toEqual({ kind: "error", status: 404, code: "not_found" });
  });

  it("offers both a manual and a rule group, so both edit shapes are reachable", () => {
    const groups = bodyOf(read("/api/prohibitorum/groups", config())) as Array<{
      kind: string;
      rule?: unknown;
    }>;
    expect(groups.map((group) => group.kind)).toEqual([
      "manual",
      "rule",
      "manual",
    ]);
    expect(groups[1]?.rule).toBeDefined();
    expect(groups[0]?.rule).toBeUndefined();
  });

  it("lists no group when the panel is set to none", () => {
    const current = config((draft) => {
      draft.admin.groups = 0;
    });
    expect(bodyOf(read("/api/prohibitorum/groups", current))).toEqual([]);
  });

  it("refuses a new group whose identifier an existing group has, as the server does", () => {
    const body = {
      kind: "manual",
      slug: "manual-group-1",
      displayName: "Again",
      description: "",
    };
    expect(call("POST", "/api/prohibitorum/groups", writes(), body)).toEqual({
      kind: "error",
      status: 409,
      code: "group_slug_conflict",
    });
    expect(
      call("POST", "/api/prohibitorum/groups", writes(), {
        ...body,
        slug: "fresh",
      }),
    ).toMatchObject({ kind: "json" });
  });

  it("refuses creating an invitation when the panel says it fails, and only then", () => {
    const path = "/api/prohibitorum/invitations";
    expect(
      call(
        "POST",
        path,
        config((draft) => {
          draft.writes = true;
          draft.admin.invitationCreateFails = true;
        }),
        { role: "user" },
      ),
    ).toMatchObject({ kind: "error", status: 500 });
    expect(call("POST", path, writes(), { role: "user" })).toMatchObject({
      kind: "json",
    });
  });

  it("pages invitations and names their upstream provider", () => {
    const invitations = bodyOf(
      read(
        "/api/prohibitorum/invitations",
        config((draft) => {
          draft.admin.invitations = 2;
        }),
      ),
    ) as { items: Array<{ expectedUpstreamIdpSlug?: string }> };
    expect(invitations.items).toHaveLength(2);
    expect(invitations.items[0]?.expectedUpstreamIdpSlug).toBe("provider-1");
    expect(invitations.items[1]?.expectedUpstreamIdpSlug).toBeUndefined();
  });

  it("leaves the link off an administrator invitation while the sudo window is closed", () => {
    type Row = { role: string; token?: string; url?: string };
    const rows = (fresh: boolean) =>
      (
        bodyOf(
          read(
            "/api/prohibitorum/invitations",
            config((draft) => {
              draft.admin.invitations = 2;
              draft.sudo.fresh = fresh;
            }),
          ),
        ) as { items: Row[] }
      ).items;

    const [admin, user] = rows(false);
    expect(admin?.role).toBe("admin");
    expect(admin?.token).toBeUndefined();
    expect(admin?.url).toBeUndefined();
    expect(user?.token).toBe("mock-invitation-2");
    expect(rows(true)[0]?.token).toBe("mock-invitation-1");
  });

  it("publishes the search fields and operators the advanced filter reads", () => {
    const page = bodyOf(
      read("/api/prohibitorum/identity-providers", config()),
    ) as {
      items: Array<{
        slug: string;
        searchFields: Array<{ operators: string[] }>;
      }>;
      nextCursor: string;
    };
    expect(page.items[0]?.searchFields).toEqual([
      { key: "email", operators: ["exact", "prefix", "contains"] },
      { key: "subject", operators: ["exact"] },
    ]);
  });

  it("sets every VRChat operator session from the panel", () => {
    const sessions = (operatorSession: "valid" | "expired" | "none") => {
      const page = bodyOf(
        read(
          "/api/prohibitorum/identity-providers",
          config((draft) => {
            draft.admin.operatorSession = operatorSession;
          }),
        ),
      ) as {
        items: Array<{ protocol: string; secretStatus: string }>;
      };
      return page.items
        .filter((item) => item.protocol === "vrchat")
        .map((item) => item.secretStatus);
    };
    expect(new Set(sessions("expired"))).toEqual(new Set(["invalid"]));
    expect(new Set(sessions("none"))).toEqual(new Set(["unconfigured"]));
    expect(new Set(sessions("valid"))).toEqual(new Set(["valid"]));
  });

  it("answers an account's access lists as the server does, and empties or lengthens them from the panel", () => {
    const lists = (access: "fixture" | "empty" | "long", id = 2) => {
      const current = config((draft) => {
        draft.admin.accountAccess = access;
      });
      const at = (suffix: string) =>
        bodyOf(
          read(
            `/api/prohibitorum/accounts/{id}/${suffix}`,
            current,
            `http://localhost/api/prohibitorum/accounts/${id}/${suffix}`,
          ),
        );
      return {
        identities: at("identities") as { subject: string }[],
        credentials: at("credentials") as { items: unknown[] },
        sessions: at("sessions") as {
          items: { userAgent?: string }[];
        },
        tokens: at("tokens") as { items: unknown[] },
      };
    };

    const fixture = lists("fixture");
    // Account 2 is the second row: two identities, one passkey, two sessions.
    expect(fixture.identities).toHaveLength(2);
    expect(fixture.credentials.items).toHaveLength(1);
    expect(fixture.sessions.items).toHaveLength(2);
    expect(Array.isArray(fixture.credentials.items)).toBe(true);
    expect(Array.isArray(fixture.sessions.items)).toBe(true);

    const empty = lists("empty");
    expect(empty.identities).toEqual([]);
    expect(empty.credentials.items).toEqual([]);
    expect(empty.sessions.items).toEqual([]);
    expect(empty.tokens.items).toEqual([]);

    const long = lists("long");
    expect(
      long.sessions.items.some((s) => (s.userAgent?.length ?? 0) > 150),
    ).toBe(true);
    expect(long.identities.some((i) => i.subject.length > 100)).toBe(true);
    expect(long.tokens.items.length).toBeGreaterThan(1);
  });

  it("refuses an operator check when the panel says so", () => {
    const reply = call(
      "POST",
      "/api/prohibitorum/identity-providers/{slug}/operator-session/validate",
      config((draft) => {
        draft.writes = true;
        draft.admin.operatorCheckFails = true;
      }),
    );
    expect(reply).toMatchObject({ kind: "error", status: 429 });
  });

  it("derives readiness from the credential, as the server does", () => {
    const page = bodyOf(
      read(
        "/api/prohibitorum/identity-providers",
        config(() => {}),
      ),
    ) as {
      items: Array<{
        protocol: string;
        ready: boolean;
        secretConfigured: boolean;
        secretStatus: string;
        config: { tokenAuthMethod?: string };
      }>;
    };
    for (const item of page.items) {
      const publicClient = item.config.tokenAuthMethod === "none";
      expect(item.ready).toBe(
        publicClient ||
          (item.secretConfigured && item.secretStatus !== "invalid"),
      );
    }
  });

  it("lets the not-ready mask take the credential away from an enabled provider", () => {
    const page = bodyOf(
      read(
        "/api/prohibitorum/identity-providers",
        config((draft) => {
          draft.admin.providerNotReadyMask = "x.xo";
        }),
      ),
    ) as {
      items: Array<{
        slug: string;
        ready: boolean;
        disabled: boolean;
        secretConfigured: boolean;
        secretStatus: string;
      }>;
    };
    // An OIDC secret that is missing.
    expect(page.items[0]).toMatchObject({
      ready: false,
      secretConfigured: false,
    });
    // A VRChat session that has expired.
    const third = page.items[2];
    expect(third).toMatchObject({
      slug: "provider-3",
      ready: false,
      secretConfigured: true,
      secretStatus: "invalid",
    });
    expect(third?.disabled).toBe(false);
    // A public client needs none, so a supplied credential changes nothing.
    expect(page.items[3]?.ready).toBe(true);
  });

  it("lets the not-ready mask break a public client's connection", () => {
    const page = bodyOf(
      read(
        "/api/prohibitorum/identity-providers",
        config((draft) => {
          draft.admin.providerNotReadyMask = "...x";
        }),
      ),
    ) as {
      items: Array<{
        ready: boolean;
        secretConfigured: boolean;
        config: { tokenAuthMethod?: string };
      }>;
    };
    expect(page.items[3]?.config.tokenAuthMethod).toBe("none");
    expect(page.items[3]).toMatchObject({
      ready: false,
      secretConfigured: false,
    });
  });

  it("lets the not-ready mask remove a Steam key", () => {
    const page = bodyOf(
      read(
        "/api/prohibitorum/identity-providers",
        config((draft) => {
          draft.admin.providerNotReadyMask = ".x";
        }),
      ),
    ) as {
      items: Array<{
        protocol: string;
        ready: boolean;
        secretConfigured: boolean;
      }>;
    };
    expect(page.items[1]).toMatchObject({
      protocol: "steam",
      ready: false,
      secretConfigured: false,
    });
  });

  it("lists as many applications for a group as its own count says", () => {
    const current = config((draft) => {
      draft.admin.groups = 4;
    });
    const applications = (id: number) =>
      (
        bodyOf(
          read(
            "/api/prohibitorum/groups/{groupId}/applications",
            current,
            `http://localhost/api/prohibitorum/groups/${id}/applications`,
          ),
        ) as { items: { kind: string }[] }
      ).items;

    expect(applications(1)).toHaveLength(0);
    expect(applications(3)).toHaveLength(2);
    expect(applications(4).map((application) => application.kind)).toEqual([
      "oidc",
      "saml",
      "forward_auth",
    ]);
  });

  it("pages a rule's accounts by cursor with the whole total on every page", () => {
    const current = writes();
    current.admin.ruleAccounts = 120;
    const draft = { fact: "login_method", method: "passkey" };
    const page = (cursor?: string) =>
      bodyOf(
        call("POST", "/api/prohibitorum/groups/rule-preview", current, {
          version: 1,
          condition: draft,
          ...(cursor === undefined ? {} : { cursor }),
        }),
      ) as { items: unknown[]; matchedCount: number; nextCursor: string };

    const first = page();
    expect(first.items).toHaveLength(50);
    expect(first.matchedCount).toBe(60);
    expect(first.nextCursor).not.toBe("");
    const last = page(page(first.nextCursor).nextCursor);
    expect(last.items).toHaveLength(20);
    expect(last.matchedCount).toBe(60);
    expect(last.nextCursor).toBe("");
  });

  it("makes a rule's matches sparse when only every Nth account matches", () => {
    const current = writes();
    current.admin.ruleAccounts = 500;
    current.admin.ruleMatchEvery = 350;
    const reply = call(
      "POST",
      "/api/prohibitorum/groups/rule-preview",
      current,
      {
        version: 1,
        condition: { fact: "login_method", method: "passkey" },
        limit: 100,
      },
    );
    const page = bodyOf(reply) as {
      items: { matched: boolean }[];
      matchedCount: number;
    };

    expect(page.matchedCount).toBe(1);
    expect(page.items.some((item) => item.matched)).toBe(false);
  });

  it("serves a manual group's decisions in pages of the server's default size", () => {
    const current = config((draft) => {
      draft.session.role = "admin";
      draft.admin.groupDecisions = 120;
    });
    const page = (cursor?: string) =>
      bodyOf(
        read(
          "/api/prohibitorum/groups/{groupId}/decisions",
          current,
          `http://localhost/api/prohibitorum/groups/1/decisions${
            cursor === undefined ? "" : `?cursor=${cursor}`
          }`,
        ),
      ) as { items: { effect: string }[]; nextCursor: string };

    const first = page();
    expect(first.items).toHaveLength(50);
    expect(first.nextCursor).not.toBe("");
    const second = page(first.nextCursor);
    const last = page(second.nextCursor);
    expect(second.items).toHaveLength(50);
    expect(last.items).toHaveLength(20);
    expect(last.nextCursor).toBe("");
    expect(first.items.filter((item) => item.effect === "deny")).toHaveLength(
      16,
    );
  });

  it("names decision accounts as the directory does", () => {
    const current = config((draft) => {
      draft.session.role = "admin";
      draft.session.username = "root";
      draft.session.displayName = "Root User";
    });
    const decisions = bodyOf(
      read(
        "/api/prohibitorum/groups/{groupId}/decisions",
        current,
        "http://localhost/api/prohibitorum/groups/1/decisions",
      ),
    ) as { items: { account: { id: number; username: string } }[] };
    const directory = bodyOf(read("/api/prohibitorum/accounts", current)) as {
      items: { id: number; username: string; displayName: string }[];
    };

    for (const { account } of decisions.items) {
      const row = directory.items.find((item) => item.id === account.id);
      if (row) expect(account.username).toBe(row.username);
    }
    expect(decisions.items[0]?.account.username).toBe("root");
  });

  it("pages decisions by the panel's page size and can refuse later pages", () => {
    const current = config((draft) => {
      draft.session.role = "admin";
      draft.admin.groupDecisions = 5;
      draft.admin.groupDecisionsPageSize = 2;
    });
    const url = (cursor?: string) =>
      `http://localhost/api/prohibitorum/groups/1/decisions${
        cursor === undefined ? "" : `?cursor=${cursor}`
      }`;
    const path = "/api/prohibitorum/groups/{groupId}/decisions";
    const first = bodyOf(read(path, current, url())) as {
      items: unknown[];
      nextCursor: string;
    };
    expect(first.items).toHaveLength(2);
    expect(first.nextCursor).not.toBe("");

    current.admin.groupDecisionsLaterPagesFail = true;
    expect(read(path, current, url(first.nextCursor))).toMatchObject({
      kind: "error",
      status: 500,
    });
    expect(read(path, current, url())).toMatchObject({ kind: "json" });
  });

  it("serves no decisions when the panel says none", () => {
    const current = config((draft) => {
      draft.session.role = "admin";
      draft.admin.groupDecisions = 0;
    });
    const page = bodyOf(
      read(
        "/api/prohibitorum/groups/{groupId}/decisions",
        current,
        "http://localhost/api/prohibitorum/groups/1/decisions",
      ),
    ) as { items: unknown[]; nextCursor: string };

    expect(page).toEqual({ items: [], nextCursor: "" });
  });

  it("clamps a rule preview's page to the server's largest", () => {
    const current = writes();
    current.admin.ruleAccounts = 300;
    const reply = call(
      "POST",
      "/api/prohibitorum/groups/rule-preview",
      current,
      {
        version: 1,
        condition: { fact: "login_method", method: "passkey" },
        limit: 500,
      },
    );

    expect((bodyOf(reply) as { items: unknown[] }).items).toHaveLength(100);
  });

  it("explains an account with the labels the server writes", () => {
    const reply = call(
      "GET",
      "/api/prohibitorum/groups/{groupId}/explain/{accountId}",
      config(),
      { groupId: 8, accountId: 4 },
    );
    const { explanation } = bodyOf(reply) as {
      explanation: { label: string; children: { label: string }[] };
    };

    expect(explanation.label).toBe("all");
    expect(explanation.children.map((child) => child.label)).toEqual([
      "login_method=passkey",
      "any",
      "not",
    ]);
  });

  it("matches nobody for a rule draft that carries no condition", () => {
    const current = writes();
    const draft = call(
      "POST",
      "/api/prohibitorum/groups/rule-preview",
      current,
      {
        version: 1,
        condition: { op: "all", children: [] },
      },
    );
    expect(bodyOf(draft)).toMatchObject({ items: [], matchedCount: 0 });
  });

  it("predicts matches for a rule draft that carries a condition", () => {
    const current = writes();
    const reply = call(
      "POST",
      "/api/prohibitorum/groups/rule-preview",
      current,
      {
        version: 1,
        condition: { fact: "login_method", method: "passkey" },
      },
    );
    const preview = bodyOf(reply) as { items: unknown[]; matchedCount: number };
    expect(preview.matchedCount).toBeGreaterThan(0);
  });

  it("shrinks the directory a create or delete left behind", () => {
    const current = writes();
    current.admin.accounts = 3;
    const deleted = call("POST", "/api/prohibitorum/accounts/delete", current, {
      id: 2,
    });
    expect(
      bodyOf(read("/api/prohibitorum/accounts", applied(deleted, current))),
    ).toMatchObject({ items: expect.any(Array) });
    expect(applied(deleted, current).admin.accounts).toBe(2);

    const created = call("POST", "/api/prohibitorum/invitations", current, {
      role: "member",
    });
    expect(bodyOf(created)).toMatchObject({
      url: expect.stringContaining("/enroll/"),
    });
    const revoked = call(
      "POST",
      "/api/prohibitorum/invitations/revoke",
      applied(created, current),
      { token: "mock-invitation-1" },
    );
    expect(applied(revoked, applied(created, current)).admin.invitations).toBe(
      current.admin.invitations,
    );
  });

  it("carries a role change back onto the signed-in session", () => {
    const current = writes();
    const reply = call("PUT", "/api/prohibitorum/accounts/{id}", current, {
      id: 1,
      username: current.session.username,
      displayName: current.session.displayName,
      role: "member",
    });
    expect(applied(reply, current).session.role).toBe("member");
    expect(
      bodyOf(read("/api/prohibitorum/me", applied(reply, current))),
    ).toMatchObject({ role: "member" });
  });
});

describe("mocked avatar", () => {
  const avatarPath = "/api/prohibitorum/me/avatar";
  const selection = "/api/prohibitorum/me/avatar/selection";
  type MyAvatar = components["schemas"]["MyAvatarView"];
  const avatarOf = (current: MockConfig) =>
    bodyOf(read(avatarPath, current)) as MyAvatar;
  const sessionOf = (current: MockConfig) =>
    bodyOf(read("/api/prohibitorum/me", current)) as Session;

  it("lists the upload first, then each provider's picture, and the session agrees", () => {
    const current = writes();
    const avatar = avatarOf(current);
    expect(avatar.activeSource).toBe("user");
    expect(avatar.sources?.map((entry) => entry.source)).toEqual([
      "user",
      "upstream:provider-1",
      "upstream:provider-2",
    ]);
    expect(avatar.sources?.[1]?.label).toBe("Example IdP 1");
    expect(sessionOf(current)).toMatchObject({
      avatarSource: "user",
      avatarUrl: avatar.sources?.[0]?.url,
    });
  });

  it("shows an upload at once for an account that has never chosen", () => {
    const current = config((draft) => {
      draft.writes = true;
      draft.avatar.upload = false;
      draft.avatar.active = "upstream:provider-1";
    });
    const next = applied(call("PUT", avatarPath, current), current);
    expect(avatarOf(next).activeSource).toBe("user");
  });

  it("keeps the chosen picture when an account that has chosen uploads", () => {
    const current = config((draft) => {
      draft.writes = true;
      draft.avatar.upload = false;
      draft.avatar.active = "upstream:provider-2";
      draft.avatar.selected = true;
    });
    const next = applied(call("PUT", avatarPath, current), current);
    expect(avatarOf(next).activeSource).toBe("upstream:provider-2");
    expect(avatarOf(next).sources?.[0]?.source).toBe("user");
  });

  it("falls back to the first provider's picture when the upload in use is removed", () => {
    const current = writes();
    const next = applied(call("DELETE", avatarPath, current), current);
    expect(avatarOf(next).activeSource).toBe("upstream:provider-1");
    expect(avatarOf(next).sources?.some((e) => e.source === "user")).toBe(
      false,
    );
  });

  it("falls back to no picture when there is no provider's picture", () => {
    const current = config((draft) => {
      draft.writes = true;
      draft.avatar.upstreams = 0;
    });
    const next = applied(call("DELETE", avatarPath, current), current);
    expect(avatarOf(next)).toEqual({ activeSource: "none", sources: [] });
    expect(sessionOf(next).avatarUrl).toBeUndefined();
  });

  it("records a choice, and refuses a source that is not stored", () => {
    const current = writes();
    const next = applied(
      call("PUT", selection, current, { source: "upstream:provider-2" }),
      current,
    );
    expect(avatarOf(next).activeSource).toBe("upstream:provider-2");
    expect(next.avatar.selected).toBe(true);
    expect(
      call("PUT", selection, current, { source: "upstream:provider-3" }),
    ).toMatchObject({
      kind: "error",
      status: 400,
      code: "avatar_source_unavailable",
    });
  });
});

describe("mocked logs, settings and signing keys", () => {
  type Page<T> = { items: T[]; nextCursor: string };
  type Event = {
    factor: string;
    event: string;
    at: string;
    accountId?: number;
    accountUsername?: string;
  };
  type Key = { kid: string; status: string };

  it("refuses reading the audit log when the panel says it fails, and only then", () => {
    const path = "/api/prohibitorum/audit-events";
    expect(
      read(
        path,
        config((draft) => {
          draft.admin.auditFails = true;
        }),
      ),
    ).toMatchObject({ kind: "error", status: 500 });
    expect(read(path, config())).toMatchObject({ kind: "json" });
  });

  it("refuses the later pages of signing keys on request", () => {
    const path = "/api/prohibitorum/signing-keys";
    const many = (fails: boolean) =>
      config((draft) => {
        draft.admin.signingKeys = 12;
        draft.admin.signingKeysLaterPageFails = fails;
      });
    const second = (current: ReturnType<typeof many>) =>
      read(path, current, `http://localhost${path}?cursor=10`);
    expect(second(many(true))).toMatchObject({ kind: "error", status: 500 });
    expect(second(many(false))).toMatchObject({ kind: "json" });
    expect(read(path, many(true))).toMatchObject({ kind: "json" });
  });

  it("pages the audit log and applies the server's filters", () => {
    const current = config((draft) => {
      draft.admin.auditEvents = 24;
    });
    const first = bodyOf(
      read("/api/prohibitorum/audit-events", current),
    ) as Page<Event>;
    expect(first.items).toHaveLength(mockPageSize);
    expect(first.nextCursor).toBe(String(mockPageSize));
    // Some events belong to an account, named; some to nobody.
    const all = bodyOf(
      read(
        "/api/prohibitorum/audit-events",
        current,
        "http://localhost/api/prohibitorum/audit-events?cursor=0",
      ),
    ) as Page<Event>;
    expect(all.items.some((item) => item.accountUsername)).toBe(true);
    expect(all.items.some((item) => item.accountId === undefined)).toBe(true);

    const failed = bodyOf(
      read(
        "/api/prohibitorum/audit-events",
        current,
        "http://localhost/api/prohibitorum/audit-events?factor=password&event=fail",
      ),
    ) as Page<Event>;
    expect(failed.items.length).toBeGreaterThan(0);
    expect(
      failed.items.every(
        (item) => item.factor === "password" && item.event === "fail",
      ),
    ).toBe(true);

    const since = new Date(Date.now() - 3 * 3_600_000).toISOString();
    const recent = bodyOf(
      read(
        "/api/prohibitorum/audit-events",
        current,
        `http://localhost/api/prohibitorum/audit-events?since=${encodeURIComponent(since)}`,
      ),
    ) as Page<Event>;
    expect(recent.items).toHaveLength(2);
    expect(recent.nextCursor).toBe("");
  });

  it("carries a saved name, per-language notices and images into /config", () => {
    let current = writes();
    for (const [method, path, body] of [
      ["PUT", "/api/prohibitorum/admin/settings", { instanceName: "Home" }],
      [
        "PUT",
        "/api/prohibitorum/admin/settings/maintenance",
        {
          maintenanceMode: true,
          maintenanceMessages: { en: "Back soon", zh: "马上回来" },
          maintenanceDefaultLocale: "en",
        },
      ],
      ["PUT", "/api/prohibitorum/admin/settings/icon", undefined],
    ] as const) {
      current = applied(call(method, path, current, body), current);
    }
    const saved = bodyOf(read("/api/prohibitorum/config", current)) as {
      instanceName: string;
      maintenanceMode: boolean;
      maintenanceMessages: Record<string, string>;
      maintenanceDefaultLocale: string;
      hasCustomIcon: boolean;
      iconEtag: string;
    };
    expect(saved).toMatchObject({
      instanceName: "Home",
      maintenanceMode: true,
      maintenanceMessages: { en: "Back soon", zh: "马上回来" },
      maintenanceDefaultLocale: "en",
      hasCustomIcon: true,
    });

    // Clearing the override falls back to the configured name, and removing
    // the icon is a new version of it.
    const before = saved.iconEtag;
    current = applied(
      call("PUT", "/api/prohibitorum/admin/settings", current, {
        instanceName: "",
      }),
      current,
    );
    current = applied(
      call("DELETE", "/api/prohibitorum/admin/settings/icon", current),
      current,
    );
    const cleared = bodyOf(read("/api/prohibitorum/config", current)) as {
      instanceName: string;
      hasCustomIcon: boolean;
      iconEtag: string;
    };
    expect(cleared.instanceName).toBe("Prohibitorum (mock)");
    expect(cleared.hasCustomIcon).toBe(false);
    expect(cleared.iconEtag).not.toBe(before);
  });

  it("validates the maintenance PUT the way the server does", () => {
    const base = writes();
    const cases: [
      string,
      Record<string, unknown>,
      { status: number; code: string },
    ][] = [
      [
        "unknown language key",
        {
          maintenanceMode: true,
          maintenanceMessages: { fr: "Bonjour" },
          maintenanceDefaultLocale: "en",
        },
        { status: 400, code: "bad_request" },
      ],
      [
        "missing default language",
        {
          maintenanceMode: true,
          maintenanceMessages: { zh: "维护中" },
          maintenanceDefaultLocale: "en",
        },
        { status: 400, code: "maintenance_default_notice_required" },
      ],
      [
        "unknown default language",
        {
          maintenanceMode: true,
          maintenanceMessages: { en: "Hi" },
          maintenanceDefaultLocale: "fr",
        },
        { status: 400, code: "bad_request" },
      ],
      [
        "notice over the limit",
        {
          maintenanceMode: true,
          maintenanceMessages: { en: "x".repeat(501) },
          maintenanceDefaultLocale: "en",
        },
        { status: 400, code: "bad_request" },
      ],
    ];
    for (const [name, body, want] of cases) {
      const reply = call(
        "PUT",
        "/api/prohibitorum/admin/settings/maintenance",
        base,
        body,
      );
      expect(reply, name).toEqual({ kind: "error", ...want });
    }
    // An all-empty PUT clears the notices and is accepted.
    const cleared = applied(
      call("PUT", "/api/prohibitorum/admin/settings/maintenance", base, {
        maintenanceMode: false,
        maintenanceMessages: {},
        maintenanceDefaultLocale: "en",
      }),
      base,
    );
    expect(bodyOf(read("/api/prohibitorum/config", cleared))).toMatchObject({
      maintenanceMessages: {},
    });
  });

  it("keeps the sign-in page's appearance, images and key in step with /config", () => {
    let current = writes();
    const configOf = (at: MockConfig) =>
      bodyOf(read("/api/prohibitorum/config", at)) as PublicConfig;
    expect(configOf(current).loginImages).toEqual([]);

    const upload = call(
      "POST",
      "/api/prohibitorum/admin/settings/login-images",
      current,
    );
    expect(upload).toMatchObject({ kind: "json", status: 201 });
    current = applied(upload, current);
    current = applied(
      call("POST", "/api/prohibitorum/admin/settings/login-images", current),
      current,
    );
    const images = configOf(current).loginImages;
    expect(images.map((image) => image.id)).toEqual([1, 2]);
    expect(images[0]?.url.startsWith("data:image/svg+xml")).toBe(true);

    const full = config((draft) => {
      draft.writes = true;
      draft.instance.loginImageCount = 10;
    });
    expect(
      call("POST", "/api/prohibitorum/admin/settings/login-images", full),
    ).toMatchObject({ kind: "error", status: 409, code: "login_images_full" });

    const appearance = structuredClone(
      defaultMockConfig.instance.loginAppearance,
    );
    appearance.background.source = "unsplash";
    expect(
      call(
        "PUT",
        "/api/prohibitorum/admin/settings/login-appearance",
        current,
        {
          appearance,
        },
      ),
    ).toMatchObject({ kind: "error", code: "unsplash_key_required" });
    current = applied(
      call(
        "PUT",
        "/api/prohibitorum/admin/settings/login-appearance",
        current,
        {
          appearance,
          unsplashAccessKey: "good-key",
        },
      ),
      current,
    );
    expect(configOf(current).loginAppearance.background.source).toBe(
      "unsplash",
    );
    expect(
      bodyOf(
        read("/api/prohibitorum/admin/settings/login-appearance", current),
      ),
    ).toMatchObject({ hasUnsplashKey: true });
    const unsplash = bodyOf(read("/branding/wallpaper", current)) as Wallpaper;
    expect(unsplash.source).toBe("unsplash");
    expect(unsplash.pictures.map((picture) => picture.photographer)).toEqual([
      "Mock Photographer 1",
      "Mock Photographer 2",
      "Mock Photographer 3",
      "Mock Photographer 4",
      "Mock Photographer 5",
    ]);
    expect(new Set(unsplash.pictures.map((p) => p.imageUrl)).size).toBe(5);
    expect(
      call(
        "DELETE",
        "/api/prohibitorum/admin/settings/login-appearance/unsplash-key",
        current,
      ),
    ).toMatchObject({
      kind: "error",
      status: 409,
      code: "unsplash_key_in_use",
    });

    current = applied(
      call(
        "DELETE",
        "/api/prohibitorum/admin/settings/login-images/{id}",
        current,
        {
          id: 1,
        },
      ),
      current,
    );
    expect(configOf(current).loginImages).toHaveLength(1);
    expect(
      call(
        "DELETE",
        "/api/prohibitorum/admin/settings/login-images/{id}",
        current,
        {
          id: 9,
        },
      ),
    ).toMatchObject({
      kind: "error",
      status: 404,
      code: "login_image_not_found",
    });
  });

  it("describes a Bing wallpaper with or without its caption", () => {
    const bing = config((draft) => {
      draft.instance.loginAppearance.background.source = "bing";
      draft.instance.loginAppearance.background.bing.showCaption = false;
    });
    const hidden = bodyOf(read("/branding/wallpaper", bing)) as Wallpaper;
    expect(hidden.source).toBe("bing");
    expect(hidden.pictures).toHaveLength(1);
    expect(hidden.pictures[0]?.title).toBeUndefined();
    const preview = bodyOf(
      read(
        "/api/prohibitorum/admin/settings/login-appearance/wallpaper",
        bing,
        "http://localhost/api/prohibitorum/admin/settings/login-appearance/wallpaper?source=bing&market=en-US",
      ),
    ) as Wallpaper;
    expect(preview.pictures[0]?.title).toContain("en-US");
    expect(read("/branding/wallpaper", config())).toMatchObject({
      kind: "error",
      code: "wallpaper_not_configured",
    });
  });

  it("answers a Pixabay batch with this site's addresses and authors alone", () => {
    const withKey = config((draft) => {
      draft.instance.loginAppearance.background.source = "pixabay";
      draft.instance.hasPixabayKey = true;
    });
    const wallpaper = bodyOf(read("/branding/wallpaper", withKey)) as Wallpaper;
    expect(wallpaper.source).toBe("pixabay");
    expect(wallpaper.pictures).toHaveLength(4);
    for (const [i, picture] of wallpaper.pictures.entries()) {
      expect(picture.imageUrl).toBe(
        `/branding/wallpaper/images/pixabay/${100 + i}`,
      );
      expect(picture.photographer).toBe(`Mock 作者${i + 1}`);
      expect(picture.photoUrl).toBe(
        `https://pixabay.com/photos/ridge-${100 + i}/`,
      );
      expect(picture.title).toBeUndefined();
      expect(picture.photographerUrl).toBeUndefined();
    }
    const preview = bodyOf(
      read(
        "/api/prohibitorum/admin/settings/login-appearance/wallpaper",
        withKey,
        "http://localhost/api/prohibitorum/admin/settings/login-appearance/wallpaper?source=pixabay&query=%E9%9B%AA%E5%B1%B1&lang=zh",
      ),
    ) as Wallpaper;
    expect(preview.source).toBe("pixabay");
    // No key saved: both the public page and the preview say so.
    expect(
      read(
        "/branding/wallpaper",
        config((draft) => {
          draft.instance.loginAppearance.background.source = "pixabay";
        }),
      ),
    ).toMatchObject({ kind: "json" });
    expect(
      read(
        "/api/prohibitorum/admin/settings/login-appearance/wallpaper",
        config((draft) => {
          draft.instance.loginAppearance.background.source = "pixabay";
        }),
        "http://localhost/api/prohibitorum/admin/settings/login-appearance/wallpaper?source=pixabay&query=x&lang=zh",
      ),
    ).toMatchObject({ kind: "error", code: "pixabay_key_required" });
    // A key starting with "bad" is one Pixabay refuses.
    const appearance = structuredClone(
      defaultMockConfig.instance.loginAppearance,
    );
    appearance.background.source = "pixabay";
    expect(
      call(
        "PUT",
        "/api/prohibitorum/admin/settings/login-appearance",
        writes(),
        { appearance, pixabayApiKey: "bad-key" },
      ),
    ).toMatchObject({ kind: "error", code: "pixabay_key_invalid" });
    // The key cannot be removed while Pixabay is saved; after moving on it
    // can. (The mock answers writes only while they are enabled.)
    const inUseCfg = config((draft) => {
      draft.writes = true;
      draft.instance.loginAppearance.background.source = "pixabay";
      draft.instance.hasPixabayKey = true;
    });
    expect(
      call(
        "DELETE",
        "/api/prohibitorum/admin/settings/login-appearance/pixabay-key",
        inUseCfg,
      ),
    ).toMatchObject({ kind: "error", code: "pixabay_key_in_use" });
    const movedOn = config((draft) => {
      draft.writes = true;
      draft.instance.loginAppearance.background.source = "none";
      draft.instance.hasPixabayKey = true;
    });
    expect(
      call(
        "DELETE",
        "/api/prohibitorum/admin/settings/login-appearance/pixabay-key",
        movedOn,
      ),
    ).toMatchObject({ kind: "empty", status: 204 });
  });

  it("stores the client-IP policy it was sent", () => {
    const policy = {
      strategy: "forwarded",
      header: "",
      trustedProxies: ["10.0.0.0/8", "2001:db8::/32"],
    };
    const current = applied(
      call(
        "PUT",
        "/api/prohibitorum/admin/settings/client-ip",
        writes(),
        policy,
      ),
      writes(),
    );
    expect(
      bodyOf(read("/api/prohibitorum/admin/settings/client-ip", current)),
    ).toEqual(policy);
  });

  it("moves signing keys through their states as the handlers do", () => {
    let current = writes();
    const keys = () =>
      (bodyOf(read("/api/prohibitorum/signing-keys", current)) as Page<Key>)
        .items;
    expect(keys().map((key) => key.status)).toEqual([
      "pending",
      "active",
      "decommissioning",
      "retired",
    ]);

    // A new key is pending and on top; the others keep their ids.
    const before = keys().map((key) => key.kid);
    const generated = call(
      "POST",
      "/api/prohibitorum/signing-keys/generate",
      current,
      {},
    );
    expect(generated).toMatchObject({ kind: "json", status: 201 });
    current = applied(generated, current);
    expect(
      keys()
        .slice(1)
        .map((key) => key.kid),
    ).toEqual(before);
    expect(keys()[0]?.status).toBe("pending");

    // Activating one pending key retires the signer.
    const target = keys()[1]?.kid ?? "";
    current = applied(
      call("POST", "/api/prohibitorum/signing-keys/{kid}/activate", current, {
        kid: target,
      }),
      current,
    );
    expect(keys().map((key) => key.status)).toEqual([
      "pending",
      "active",
      "decommissioning",
      "decommissioning",
      "retired",
    ]);

    // The signer cannot be retired, and a key that is not pending cannot be
    // activated.
    expect(
      call("POST", "/api/prohibitorum/signing-keys/{kid}/retire", current, {
        kid: target,
      }),
    ).toMatchObject({ code: "active_key_no_replacement", status: 409 });
    expect(
      call("POST", "/api/prohibitorum/signing-keys/{kid}/activate", current, {
        kid: target,
      }),
    ).toMatchObject({ code: "credential_not_found", status: 404 });

    current = applied(
      call("POST", "/api/prohibitorum/signing-keys/{kid}/retire", current, {
        kid: keys()[0]?.kid ?? "",
      }),
      current,
    );
    expect(keys()[0]?.status).toBe("decommissioning");
  });
});

describe("mocked writes", () => {
  it("signs the approved device in as one more session", () => {
    const current = writes();
    const reply = call(
      "POST",
      "/api/prohibitorum/me/devices/pair/approve",
      current,
      { code: "ABCD2345" },
    );
    expect(reply).toMatchObject({ kind: "empty", status: 204 });
    expect(applied(reply, current).lists.sessions).toBe(
      current.lists.sessions + 1,
    );

    const full = config((draft) => {
      draft.writes = true;
      draft.lists.sessions = mockListMax;
    });
    expect(
      applied(
        call("POST", "/api/prohibitorum/me/devices/pair/approve", full, {
          code: "ABCD2345",
        }),
        full,
      ).lists.sessions,
    ).toBe(mockListMax);
  });

  it("leaves a write to the server until the switch is on", () => {
    expect(call("POST", "/api/prohibitorum/auth/logout")).toBeUndefined();
    expect(
      call("POST", "/api/prohibitorum/auth/logout", writes()),
    ).toMatchObject({ kind: "empty", status: 204 });
  });

  it("fails a write it has no fixture for once writes are on", () => {
    const current = writes();
    for (const [method, path] of [
      ["POST", "/api/prohibitorum/accounts"],
      ["DELETE", "/api/prohibitorum/me"],
    ] as const) {
      expect(call(method, path, current)).toEqual({
        kind: "error",
        status: 501,
        code: "mock_unmocked",
        details: { method, path },
      });
    }
  });

  it("signs the panel out on logout, so the next read is anonymous", () => {
    const current = writes();
    const reply = call("POST", "/api/prohibitorum/auth/logout", current);
    expect(reply).toMatchObject({ kind: "empty", status: 204 });
    const signedOut = applied(reply, current);

    expect(read("/api/prohibitorum/me", signedOut)).toEqual({
      kind: "error",
      status: 401,
      code: "no_session",
    });
  });

  it("applies the new display name the profile write carried", () => {
    const current = writes();
    const reply = call("PUT", "/api/prohibitorum/me", current, {
      displayName: "Ada Lovelace",
    });
    expect(bodyOf(reply)).toMatchObject({
      displayName: "Ada Lovelace",
      username: current.session.username,
    });
    expect(applied(reply, current).session.displayName).toBe("Ada Lovelace");
  });

  it("shrinks the passkey list the next read returns", () => {
    const current = writes();
    current.factors.passkeys = 3;
    const reply = call(
      "POST",
      "/api/prohibitorum/me/credentials/delete",
      current,
      {
        id: 2,
      },
    );
    expect(reply).toMatchObject({ kind: "empty", status: 204 });
    expect(
      bodyOf(read("/api/prohibitorum/me/credentials", applied(reply, current))),
    ).toHaveLength(2);
  });

  it("hands out recovery codes in the shape the console accepts", () => {
    const current = writes();
    const reply = call("POST", "/api/prohibitorum/me/totp/verify", current, {
      secret_base32: "MOCK",
      code: "123456",
    });
    const codes = (bodyOf(reply) as { recovery_codes: string[] })
      .recovery_codes;
    expect(codes).toHaveLength(10);
    expect(codes.every(isValidRecoveryCode)).toBe(true);

    expect(
      bodyOf(read("/api/prohibitorum/me/factors", applied(reply, current))),
    ).toMatchObject({ totpEnrolled: true, recoveryCodesRemaining: 10 });
  });

  it("returns a created token and grows the token list", () => {
    const current = writes();
    current.lists.tokens = 1;
    const reply = call("POST", "/api/prohibitorum/me/tokens", current, {
      name: "CI",
      access: "selected_apps",
      appClientIds: ["forward-auth-1"],
    });
    expect(bodyOf(reply)).toMatchObject({
      pat: {
        name: "CI",
        access: "selected_apps",
        apps: [
          { clientId: "forward-auth-1", displayName: "Protected service 1" },
        ],
      },
    });
    // Shaped like a real token, so the reveal shows what a reader will copy.
    const token = (bodyOf(reply) as { token: string }).token;
    expect(token).toMatch(/^prohibitorum_pat_[A-Za-z0-9_-]{43}$/);
    expect(bodyOf(reply)).toMatchObject({
      pat: { tokenHint: `prohibitorum_pat_…${token.slice(-4)}` },
    });
    expect(
      bodyOf(read("/api/prohibitorum/me/tokens", applied(reply, current))),
    ).toHaveLength(2);
  });

  it("lists tokens across the four access levels", () => {
    const current = writes();
    current.lists.tokens = 4;
    const tokens = bodyOf(read("/api/prohibitorum/me/tokens", current)) as {
      access: string;
      apps: unknown[];
    }[];
    expect(tokens.map((token) => token.access)).toEqual([
      "selected_apps",
      "all_apps",
      "full",
      "sudo",
    ]);
    expect(tokens[0]?.apps).toHaveLength(2);
    expect(tokens.slice(1).every((token) => token.apps.length === 0)).toBe(
      true,
    );
  });

  it("answers a password step-up and fails the passkey one it cannot fake", () => {
    const current = writes();
    expect(
      call("POST", "/api/prohibitorum/me/sudo/begin", current, {
        method: "webauthn",
      }),
    ).toEqual({
      kind: "error",
      status: 501,
      code: "mock_unmocked",
      details: { method: "POST", path: "/api/prohibitorum/me/sudo/begin" },
    });
    expect(
      call("POST", "/api/prohibitorum/me/sudo/begin", current, {
        method: "password_totp",
      }),
    ).toMatchObject({ kind: "empty" });

    const complete = call(
      "POST",
      "/api/prohibitorum/me/sudo/complete",
      current,
    );
    expect(applied(complete, current).sudo.fresh).toBe(true);
  });
});

describe("identity provider diagnostics", () => {
  // Both are GETs: they answer with the other reads, whether or not the
  // writes switch is on.
  it("answers the effective configuration and a run's result as reads", () => {
    const effective = read(
      "/api/prohibitorum/identity-providers/{slug}/effective-config",
      config(),
      "http://localhost/api/prohibitorum/identity-providers/provider-1/effective-config",
    );
    expect(effective?.kind).toBe("json");
    const fields =
      effective?.kind === "json"
        ? Object.keys((effective.body as { fields: object }).fields)
        : [];
    expect(fields).toEqual(
      expect.arrayContaining([
        "issuer",
        "authorizationEndpoint",
        "tokenEndpoint",
        "userinfoEndpoint",
        "jwksEndpoint",
        "tokenAuthMethod",
        "pkceMethod",
        "scopes",
      ]),
    );

    const result = read(
      "/api/prohibitorum/identity-providers/{slug}/tests/{id}",
      config(),
      "http://localhost/api/prohibitorum/identity-providers/provider-1/tests/run",
    );
    expect(result?.kind).toBe("json");
  });

  it("shapes each outcome the result dialog draws", () => {
    const result = (outcome: MockConfig["admin"]["diagnosticOutcome"]) => {
      const reply = read(
        "/api/prohibitorum/identity-providers/{slug}/tests/{id}",
        config((draft) => {
          draft.admin.diagnosticOutcome = outcome;
        }),
        "http://localhost/api/prohibitorum/identity-providers/provider-1/tests/run",
      );
      return (reply?.kind === "json" ? reply.body : {}) as DiagnosticResultView;
    };

    const succeeded = result("succeeded");
    expect(succeeded.status).toBe("succeeded");
    expect(succeeded.idToken?.json).toContain('"aud":');
    expect(succeeded.userinfo?.json).toContain('"picture":');
    expect(succeeded.identity?.subject.source).toBe("id_token");
    // The picture is filled in from UserInfo, the rest from the ID token.
    expect(succeeded.identity?.picture.source).toBe("userinfo");

    const fallback = result("fallback");
    expect(fallback.idToken).toBeUndefined();
    expect(fallback.userinfo?.json).toContain('"id":9007199254740993');
    expect(fallback.identity?.issuer.source).toBe("configuration");
    expect(fallback.stages?.find((s) => s.name === "id_token")?.status).toBe(
      "skipped",
    );

    const running = result("running");
    expect(running.status).toBe("running");
    expect(running.identity).toBeUndefined();

    const failed = result("failed");
    expect(failed.status).toBe("failed");
    expect(failed.identity).toBeUndefined();
    expect(failed.idToken).toBeUndefined();
    expect(failed.userinfo).toBeUndefined();
    // The failure is the provider refusing the authorization: the callback
    // stage carries the front-channel error and its description, and no
    // stage runs after it.
    const callback = failed.stages?.find((s) => s.name === "callback");
    expect(callback?.status).toBe("failed");
    expect(callback?.errorCode).toBe("invalid_request");
    expect(callback?.errorDescription).toContain("AADSTS");
    expect(failed.stages?.some((s) => s.name === "token_exchange")).toBe(false);
  });

  it("answers the latest connection test from its knobs, as a read", () => {
    const latest = (
      outcome: MockConfig["admin"]["latestConnectionTest"],
      absent?: string,
    ) => {
      const reply = read(
        "/api/prohibitorum/identity-providers/{slug}/tests/latest",
        config((draft) => {
          draft.admin.latestConnectionTest = outcome;
          if (absent !== undefined) {
            draft.admin.latestConnectionTestAbsent = absent;
          }
        }),
      );
      expect(reply?.kind).toBe("json");
      return (
        reply?.kind === "json" ? reply.body : {}
      ) as LatestConnectionTestResponse;
    };

    expect(latest("none").latest).toBeNull();

    const passed = latest("passed", "email picture").latest;
    expect(passed?.status).toBe("succeeded");
    expect(passed?.stale).toBe(false);
    expect(Object.keys(passed?.fields ?? {}).sort()).toEqual([
      "displayName",
      "email",
      "emailVerified",
      "issuer",
      "picture",
      "subject",
      "username",
    ]);
    expect(passed?.fields.subject).toEqual({
      source: "id_token",
      claim: "sub",
      present: true,
    });
    expect(passed?.fields.email?.present).toBe(false);
    expect(passed?.fields.picture?.present).toBe(false);
    expect(passed?.fields.username?.present).toBe(true);
    // No value ever travels with the summary.
    expect(JSON.stringify(passed)).not.toContain('"value"');

    const failed = latest("failed").latest;
    expect(failed?.status).toBe("failed");
    expect(failed?.fields).toEqual({});
    expect(failed?.stale).toBe(false);

    const failedStale = latest("failed-stale").latest;
    expect(failedStale?.status).toBe("failed");
    expect(failedStale?.stale).toBe(true);
    expect(failedStale?.fields).toEqual({});

    const stale = latest("stale").latest;
    expect(stale?.status).toBe("succeeded");
    expect(stale?.stale).toBe(true);
  });

  it("starts and completes a test without a request body", () => {
    expect(
      call(
        "POST",
        "/api/prohibitorum/identity-providers/{slug}/tests",
        writes(),
      )?.kind,
    ).toBe("json");
    expect(
      call(
        "POST",
        "/api/prohibitorum/identity-providers/{slug}/tests/{id}/complete",
        writes(),
      )?.kind,
    ).toBe("json");
  });
});

describe("mocked public flows", () => {
  function consentWrite(current: MockConfig, decision: string, url: string) {
    return buildMockReply(
      {
        method: "POST",
        schemaPath: "/api/prohibitorum/consent",
        url,
        body: { ticket: "t", decision },
      },
      current,
    );
  }

  it("asks about every scope the first time, one of them the app's own", () => {
    const body = bodyOf(read("/api/prohibitorum/consent")) as ConsentRequest;
    expect(body.client.displayName).toBe("Wiki");
    expect(body.scopes).toEqual([
      "openid",
      "profile",
      "email",
      "groups",
      "offline_access",
      "identity:provider-1",
      "wiki:write",
    ]);
    expect(body.providers).toEqual({ "provider-1": "Example IdP 1" });
    expect(body.alreadyGranted).toBeUndefined();
    expect(body.account.displayName).toBe(
      defaultMockConfig.session.displayName,
    );
  });

  it("reports the first three as allowed before for more access", () => {
    const body = bodyOf(
      read(
        "/api/prohibitorum/consent",
        config((draft) => {
          draft.publicFlows.consent.grant = "incremental";
        }),
      ),
    ) as ConsentRequest;
    expect(body.alreadyGranted).toEqual(["openid", "profile", "email"]);
  });

  it("drops the logo and the policies the panel turns off", () => {
    const body = bodyOf(
      read(
        "/api/prohibitorum/consent",
        config((draft) => {
          draft.publicFlows.consent.logo = false;
          draft.publicFlows.consent.policy = false;
        }),
      ),
    ) as ConsentRequest;
    expect(body.client).toEqual({
      clientId: "wiki",
      displayName: "Wiki",
      tosUri: "https://wiki.example.test/terms",
    });
  });

  it("answers a spent ticket as the server does, for both reads", () => {
    const spent = config((draft) => {
      draft.publicFlows.consent.ticketValid = false;
    });
    for (const path of [
      "/api/prohibitorum/consent",
      "/api/prohibitorum/saml-consent",
    ]) {
      expect(read(path, spent)).toMatchObject({
        kind: "error",
        status: 400,
        code: "invalid_consent_ticket",
      });
    }
  });

  it("sends a SAML service as many attributes as the panel says, none at 0", () => {
    const attributes = (count: number) =>
      (
        bodyOf(
          read(
            "/api/prohibitorum/saml-consent",
            config((draft) => {
              draft.publicFlows.consent.samlAttributes = count;
            }),
          ),
        ) as SamlConsentRequest
      ).attributes;
    expect(attributes(3)).toEqual(["显示名称", "邮箱地址", "用户组"]);
    expect(attributes(0)).toEqual([]);
  });

  it("resumes an allowed consent at its return_to, and goes home otherwise", () => {
    const at = (returnTo: string) =>
      `http://localhost/api/prohibitorum/consent?return_to=${encodeURIComponent(returnTo)}`;
    expect(bodyOf(consentWrite(writes(), "approve", at("/apps")))).toEqual({
      redirect: "/apps",
    });
    for (const outside of ["//evil.example", "https://evil.example", ""]) {
      expect(bodyOf(consentWrite(writes(), "approve", at(outside)))).toEqual({
        redirect: "/",
      });
    }
    expect(bodyOf(consentWrite(writes(), "deny", at("/apps")))).toEqual({
      redirect: "/",
    });
  });
});

describe("mocked enrollment and federation pages", () => {
  type Preview = components["schemas"]["EnrollmentPreview"];
  const enrollment = "/api/prohibitorum/enrollments/{token}";

  function preview(overrides: (draft: MockConfig) => void = () => {}) {
    return bodyOf(read(enrollment, config(overrides))) as Preview;
  }

  it("previews what the panel sets up, with a readable preview for every intent", () => {
    for (const intent of ["bootstrap", "invite", "reset"] as const) {
      const body = preview((draft) => {
        draft.publicFlows.enrollment.intent = intent;
      });
      expect(readEnrollmentPreview(body).intent).toBe(intent);
    }
    const reset = preview((draft) => {
      draft.publicFlows.enrollment.intent = "reset";
    });
    expect(reset.target).toEqual({
      username: "mock",
      displayName: "Mock Member",
    });
  });

  it("offers only a passkey and no providers to the first administrator", () => {
    const body = preview((draft) => {
      draft.publicFlows.enrollment.intent = "bootstrap";
      draft.publicFlows.enrollment.providers = 3;
    });
    expect(body.allowedMethods).toEqual(["passkey"]);
    expect(body.providers).toBeUndefined();
  });

  it("binds an invitation to the first provider it offers, and caps the list at three", () => {
    const body = preview((draft) => {
      draft.publicFlows.enrollment.providers = 9;
      draft.publicFlows.enrollment.bound = true;
    });
    expect(body.providers?.map((provider) => provider.displayName)).toEqual([
      "GitLab",
      "VRChat",
      "Steam",
    ]);
    expect(body.expectedUpstreamIdpSlug).toBe("gitlab");
  });

  it("answers an expired link as the server does", () => {
    expect(
      read(
        enrollment,
        config((draft) => {
          draft.publicFlows.enrollment.valid = false;
        }),
      ),
    ).toMatchObject({ kind: "error", status: 410, code: "enrollment_expired" });
  });

  it("starts an invitation's provider sign-in by landing back on the invitation", () => {
    const reply = call(
      "POST",
      "/api/prohibitorum/enrollments/{token}/start-federation",
      config((draft) => {
        draft.writes = true;
      }),
      { token: "t", provider: "gitlab" },
    );
    expect(bodyOf(reply)).toEqual({ redirect: "/enroll/t" });
  });

  it("signs the new account in with its first codes, and names the provider a bound invitation needs", () => {
    const verify = "/api/prohibitorum/enrollments/{token}/password-totp/verify";
    const current = config((draft) => {
      draft.writes = true;
      draft.session.signedIn = false;
    });
    const reply = call("POST", verify, current, {
      token: "t",
      username: "carol",
      displayName: "Carol",
      password: "correct horse",
      secret_base32: "A".repeat(32),
      code: "123456",
    });
    const body = bodyOf(reply) as {
      session: { username: string };
      recoveryCodes: string[];
    };
    expect(body.session.username).toBe("carol");
    expect(body.recoveryCodes.every(isValidRecoveryCode)).toBe(true);
    const after = applied(reply, current);
    expect(after.session.signedIn).toBe(true);
    expect(after.session.username).toBe("carol");

    const bound = config((draft) => {
      draft.writes = true;
      draft.publicFlows.enrollment.bound = true;
    });
    expect(call("POST", verify, bound, { token: "t" })).toMatchObject({
      kind: "error",
      code: "enrollment_federation_required",
      details: { federationName: "GitLab" },
    });
  });

  it("leaves the passkey enrollment unmocked", () => {
    expect(
      call(
        "POST",
        "/api/prohibitorum/enrollments/{token}/register/begin",
        writes(),
        { token: "t" },
      ),
    ).toMatchObject({ kind: "error", code: "mock_unmocked" });
  });

  it("shows the prepared account's picture as the panel sets it, and confirms with the offer the panel sets", () => {
    const confirm = "/api/prohibitorum/auth/federation/-/confirm";
    const current = config((draft) => {
      draft.writes = true;
      draft.session.signedIn = false;
    });
    expect(
      (bodyOf(read(confirm, current)) as FederationConfirm).avatarUrl,
    ).toMatch(/^data:image\/svg\+xml/);
    const without = config((draft) => {
      draft.publicFlows.welcome.avatar = false;
    });
    expect(
      (bodyOf(read(confirm, without)) as FederationConfirm).avatarUrl,
    ).toBeUndefined();

    const reply = call("POST", confirm, current, {});
    expect(bodyOf(reply)).toEqual({
      redirect: "/",
      offerLocalSignin: true,
      account: { accountId: 1, u: expect.stringMatching(/^[0-9a-f]{4}$/) },
    });
    expect(applied(reply, current).session.signedIn).toBe(true);

    const expired = config((draft) => {
      draft.publicFlows.welcome.valid = false;
    });
    expect(read(confirm, expired)).toMatchObject({
      status: 401,
      code: "federation_state_invalid",
    });
  });

  it("walks a VRChat flow from the profile to the proof and finishes it", () => {
    const flow = "/api/prohibitorum/auth/federation/-/flows/{flow}";
    const current = config((draft) => {
      draft.writes = true;
      draft.session.signedIn = false;
    });
    const first = readFederationFlow(bodyOf(read(flow, current)));
    expect(first.step).toBe("identify");

    const prepared = call("POST", `${flow}/prepare`, current, {
      flow: "f",
      identity: "usr_1",
    });
    expect(readFederationFlow(bodyOf(prepared)).step).toBe("proof");
    const proof = applied(prepared, current);
    expect(readFederationFlow(bodyOf(read(flow, proof))).proofUrl).toBe(
      "http://localhost/verify/vrchat/mock-proof",
    );

    expect(
      bodyOf(call("POST", `${flow}/verify`, proof, { flow: "f" })),
    ).toEqual({
      redirect: "/",
      account: { accountId: 1, u: expect.stringMatching(/^[0-9a-f]{4}$/) },
    });
  });

  it("walks a verify-then-create invite back to its enrollment", () => {
    const verify = "/api/prohibitorum/auth/federation/-/flows/{flow}/verify";
    const invite = config((draft) => {
      draft.writes = true;
      draft.publicFlows.flow.intent = "invite";
      draft.publicFlows.flow.step = "proof";
      draft.publicFlows.enrollment.requireLocal = true;
    });
    expect(bodyOf(call("POST", verify, invite, { flow: "f" }))).toEqual({
      redirect: "/enroll/mock-invitation",
    });
  });

  it("asks for the username and reports a missing proof when the panel says so", () => {
    const verify = "/api/prohibitorum/auth/federation/-/flows/{flow}/verify";
    const at = (change: (draft: MockConfig) => void) =>
      config((draft) => {
        draft.writes = true;
        draft.publicFlows.flow.step = "proof";
        change(draft);
      });
    expect(
      call(
        "POST",
        verify,
        at((draft) => {
          draft.publicFlows.flow.requiresLocalUsername = true;
        }),
        { flow: "f" },
      ),
    ).toMatchObject({ code: "local_username_required" });
    expect(
      call(
        "POST",
        verify,
        at((draft) => {
          draft.publicFlows.flow.proofMissing = true;
        }),
        { flow: "f" },
      ),
    ).toMatchObject({ code: "vrchat_proof_missing" });
    expect(
      bodyOf(
        call(
          "POST",
          verify,
          at((draft) => {
            draft.publicFlows.flow.intent = "link";
          }),
          { flow: "f" },
        ),
      ),
    ).toEqual({ redirect: "/security" });
  });
});

describe("mocked pairing of a new device", () => {
  const begin = "/api/prohibitorum/auth/devices/pair/begin";
  const status = "/api/prohibitorum/auth/devices/pair/status";
  const complete = "/api/prohibitorum/auth/devices/pair/complete";

  function start(current: MockConfig): PairingStart {
    return bodyOf(call("POST", begin, current)) as PairingStart;
  }

  function statusOf(current: MockConfig): PairingStatus {
    return bodyOf(
      read(status, current, `http://localhost${status}`),
    ) as PairingStatus;
  }

  it("starts a pairing only while writes are mocked", () => {
    expect(call("POST", begin)).toBeUndefined();
    const pairing = start(writes());
    expect(pairing.code).toMatch(/^[ABCDEFGHJKMNPQRSTUVWXYZ23456789]{8}$/);
    expect(pairing.displayCode).toBe(
      `${pairing.code.slice(0, 4)}-${pairing.code.slice(4)}`,
    );
    const left = Date.parse(pairing.expiresAt) - Date.now();
    expect(left).toBeGreaterThan(299_000);
    expect(left).toBeLessThanOrEqual(300_000);
  });

  it("approves on the configured read and signs the device in", () => {
    const current = config((draft) => {
      draft.writes = true;
      draft.session.signedIn = false;
      draft.publicFlows.pairing.approveAfterPolls = 2;
    });
    start(current);
    expect(call("POST", complete, current, {})).toMatchObject({
      code: "pairing_not_approved",
    });
    expect(statusOf(current).status).toBe("pending");
    expect(statusOf(current).status).toBe("approved");

    const reply = buildMockReply(
      {
        method: "POST",
        schemaPath: complete,
        url: `http://localhost${complete}?return_to=%2Fapps`,
        body: { remember: true },
      },
      current,
    );
    expect(bodyOf(reply)).toMatchObject({ redirect: "/apps" });
    expect(applied(reply, current).session.signedIn).toBe(true);
    // Used up: it reads as expired, and cannot be completed twice.
    expect(statusOf(current).status).toBe("expired");
    expect(call("POST", complete, current, {})).toMatchObject({
      code: "pairing_expired",
    });
  });

  it("never approves at 0, and a new pairing replaces the one before", () => {
    const current = config((draft) => {
      draft.writes = true;
      draft.publicFlows.pairing.approveAfterPolls = 0;
    });
    const first = start(current);
    for (let read = 0; read < 12; read += 1) {
      expect(statusOf(current).status).toBe("pending");
    }
    const second = start(current);
    expect(statusOf(current)).toMatchObject({
      status: "pending",
      expiresAt: second.expiresAt,
    });
    expect(second.code).not.toBe(first.code);
  });

  it("lasts as long as the panel says", () => {
    const current = config((draft) => {
      draft.writes = true;
      draft.publicFlows.pairing.expiresInSeconds = 20;
    });
    const left = Date.parse(start(current).expiresAt) - Date.now();
    expect(left).toBeGreaterThan(19_000);
    expect(left).toBeLessThanOrEqual(20_000);
  });
});

describe("mocked account emails", () => {
  type Email = components["schemas"]["EmailAddressView"];
  type AccountRow = Record<string, unknown>;
  const meEmails = "/api/prohibitorum/me/emails";

  // The address rows live in the fixtures module, shared by every test in
  // this file; resetting them keeps each test's writes out of the next one's
  // reads the way a fresh store would.
  beforeEach(() => {
    resetMockEmails();
  });

  /**
   * One request against an email path, with every `{placeholder}` filled from
   * a map: the account segment and the address segment are different fields,
   * and one number cannot stand for both.
   */
  const at = (
    schemaPath: string,
    ids: Record<string, number | string>,
    current: MockConfig,
    method = "POST",
    body?: unknown,
  ): MockReply | undefined =>
    buildMockReply(
      {
        method,
        schemaPath,
        url: `http://localhost${schemaPath.replace(
          /\{(\w+)\}/g,
          (whole, key: string) => String(ids[key] ?? whole),
        )}`,
        ...(body === undefined ? {} : { body }),
      },
      current,
    );

  const rowsOf = (reply: MockReply | undefined): Email[] =>
    (bodyOf(reply) as { emails: Email[] }).emails ?? [];

  it("seeds the admin with a code-verified primary, an upstream secondary and an unverified spare", () => {
    const rows = rowsOf(read(meEmails, config()));
    expect(rows.map((row) => row.address)).toEqual([
      "admin@example.com",
      "team@example.com",
      "spare@example.com",
    ]);
    expect(rows[0]).toMatchObject({
      verified: true,
      verifiedVia: "code",
      primary: true,
    });
    expect(rows[1]).toMatchObject({
      verified: true,
      verifiedVia: "upstream",
      verifiedProvider: "Example IdP 1",
      primary: false,
    });
    expect(rows[2]).toMatchObject({
      verified: false,
      primary: false,
    });
    expect("verifiedAt" in (rows[2] ?? {})).toBe(false);
    expect(bodyOf(read(meEmails, config()))).toMatchObject({
      deliveryAvailable: true,
      limit: 10,
    });
  });

  it("gives the member one verified primary and further accounts none", () => {
    const listAt = (id: number) =>
      rowsOf(
        read(
          "/api/prohibitorum/accounts/{id}/emails",
          config(),
          `http://localhost/api/prohibitorum/accounts/${id}/emails`,
        ),
      );
    expect(listAt(2).map((row) => row.address)).toEqual(["member@example.com"]);
    expect(listAt(2)[0]).toMatchObject({ primary: true, verified: true });
    expect(listAt(3)).toEqual([]);
    expect(
      read(
        "/api/prohibitorum/accounts/{id}/emails",
        config(),
        "http://localhost/api/prohibitorum/accounts/99/emails",
      ),
    ).toMatchObject({ kind: "error", status: 404, code: "account_not_found" });
  });

  it("carries the primary address into the account rows the directory lists", () => {
    expect(
      bodyOf(
        read(
          "/api/prohibitorum/accounts/{id}",
          config(),
          "http://localhost/api/prohibitorum/accounts/1",
        ),
      ),
    ).toMatchObject({ primaryEmail: "admin@example.com" });
    const third = bodyOf(
      read(
        "/api/prohibitorum/accounts/{id}",
        config(),
        "http://localhost/api/prohibitorum/accounts/3",
      ),
    ) as AccountRow;
    expect("primaryEmail" in third).toBe(false);
  });

  it("answers the self-service list with no_session while signed out", () => {
    expect(
      read(
        meEmails,
        config((draft) => {
          draft.session.signedIn = false;
        }),
      ),
    ).toEqual({ kind: "error", status: 401, code: "no_session" });
  });

  it("adds an address, sends a code, and verifies it with the mock's code", () => {
    const current = writes();
    const added = call("POST", meEmails, current, {
      address: "new@example.com",
    });
    expect(added).toMatchObject({ kind: "json", status: 201 });
    const row = bodyOf(added) as Email;
    expect(row).toMatchObject({ address: "new@example.com", verified: false });

    const sent = at(
      "/api/prohibitorum/me/emails/{id}/send-code",
      { id: row.id },
      current,
    );
    expect(sent).toMatchObject({ kind: "json", status: 202 });
    expect(bodyOf(sent)).toEqual({
      resendAfterSeconds: 60,
      expiresInSeconds: 900,
    });

    const verified = at(
      "/api/prohibitorum/me/emails/{id}/verify",
      { id: row.id },
      current,
      "POST",
      { code: "000000" },
    );
    expect(bodyOf(verified)).toMatchObject({
      address: "new@example.com",
      verified: true,
      verifiedVia: "code",
      verifiedAt: expect.any(String),
    });
  });

  it("refuses a code no send issued, counts a wrong one down, and then accepts any", () => {
    const current = writes();
    const added = bodyOf(
      call("POST", meEmails, current, { address: "another@example.com" }),
    ) as Email;
    const verify = (code: string) =>
      at(
        "/api/prohibitorum/me/emails/{id}/verify",
        { id: added.id },
        current,
        "POST",
        { code },
      );

    expect(verify("000000")).toEqual({
      kind: "error",
      status: 410,
      code: "email_code_expired",
    });

    at("/api/prohibitorum/me/emails/{id}/send-code", { id: added.id }, current);
    expect(verify("111111")).toEqual({
      kind: "error",
      status: 422,
      code: "email_code_invalid",
      details: { attemptsRemaining: 4 },
    });
    // After one wrong guess any six digits pass, so a walkthrough is never
    // stuck without the mock's fixed code.
    expect(bodyOf(verify("999999"))).toMatchObject({ verified: true });
  });

  it("refuses a resend inside the cooldown with 429 and the seconds left", () => {
    const current = writes();
    const added = bodyOf(
      call("POST", meEmails, current, { address: "cool@example.com" }),
    ) as Email;
    const send = () =>
      at(
        "/api/prohibitorum/me/emails/{id}/send-code",
        { id: added.id },
        current,
      );
    expect(send()).toMatchObject({ kind: "json", status: 202 });
    expect(send()).toMatchObject({
      kind: "error",
      status: 429,
      code: "rate_limited",
      details: { retryAfterSeconds: expect.any(Number) },
    });
  });

  it("fails the send for an address named fail, the way the server drops one", () => {
    const current = writes();
    const added = bodyOf(
      call("POST", meEmails, current, { address: "fail@example.com" }),
    ) as Email;
    expect(
      at(
        "/api/prohibitorum/me/emails/{id}/send-code",
        { id: added.id },
        current,
      ),
    ).toEqual({ kind: "error", status: 502, code: "email_delivery_failed" });
  });

  it("refuses the writes the server refuses, with the codes the console reads", () => {
    const current = writes();
    expect(
      call("POST", meEmails, current, { address: "not-an-address" }),
    ).toEqual({ kind: "error", status: 422, code: "email_invalid" });
    expect(
      call("POST", meEmails, current, { address: "admin@example.com" }),
    ).toEqual({ kind: "error", status: 409, code: "email_exists" });
    expect(
      call("POST", meEmails, current, { address: "member@example.com" }),
    ).toEqual({ kind: "error", status: 409, code: "email_unavailable" });
    const rows = () => rowsOf(read(meEmails, current));
    expect(
      at(
        "/api/prohibitorum/me/emails/{id}/send-code",
        { id: rows().find((row) => row.verified)?.id ?? 0 },
        current,
      ),
    ).toEqual({ kind: "error", status: 409, code: "email_already_verified" });
    expect(
      at(
        "/api/prohibitorum/me/emails/{id}",
        { id: rows().find((row) => !row.verified)?.id ?? 0 },
        current,
        "DELETE",
      ),
    ).toMatchObject({ kind: "empty", status: 204 });
    expect(
      at(
        "/api/prohibitorum/me/emails/{id}",
        { id: rows().find((row) => row.primary)?.id ?? 0 },
        current,
        "DELETE",
      ),
    ).toEqual({
      kind: "error",
      status: 409,
      code: "email_primary_undeletable",
    });
  });

  it("moves the primary between verified addresses and refuses an unverified one", () => {
    const current = writes();
    const rows = () => rowsOf(read(meEmails, current));
    expect(
      at(
        "/api/prohibitorum/me/emails/{id}/primary",
        { id: rows().find((row) => !row.verified)?.id ?? 0 },
        current,
      ),
    ).toEqual({
      kind: "error",
      status: 409,
      code: "email_not_verified_for_primary",
    });
    const moved = at(
      "/api/prohibitorum/me/emails/{id}/primary",
      { id: rows().find((row) => row.address === "team@example.com")?.id ?? 0 },
      current,
    );
    expect(rowsOf(moved).map((row) => [row.address, row.primary])).toEqual([
      ["team@example.com", true],
      ["admin@example.com", false],
      ["spare@example.com", false],
    ]);
    expect(bodyOf(moved)).toMatchObject({
      deliveryAvailable: true,
      limit: 10,
    });
  });

  it("serves the admin list with the asserting admin named where it asserted", () => {
    const current = writes();
    const listUrl = "http://localhost/api/prohibitorum/accounts/3/emails";
    const list = "/api/prohibitorum/accounts/{id}/emails";
    expect(rowsOf(read(list, current, listUrl))).toEqual([]);

    const asserted = at(
      "/api/prohibitorum/accounts/{id}/emails",
      { id: 3 },
      current,
      "POST",
      { address: "third@example.com", verified: true },
    );
    expect(bodyOf(asserted)).toMatchObject({
      verified: true,
      verifiedVia: "admin",
      verifiedBy: current.session.username,
      primary: true,
    });
    expect(rowsOf(read(list, current, listUrl))[0]).toMatchObject({
      verifiedBy: current.session.username,
    });

    // The self-service view of the same rows names nobody.
    expect(
      rowsOf(read(meEmails, current)).every(
        (row) => row.verifiedBy === undefined,
      ),
    ).toBe(true);
  });

  it("refuses the admin writes the server refuses", () => {
    const current = writes();
    const added = at(
      "/api/prohibitorum/accounts/{id}/emails",
      { id: 3 },
      current,
      "POST",
      { address: "x@example.com" },
    );
    expect(added).toMatchObject({ kind: "json", status: 201 });
    const row = bodyOf(added) as Email;
    // Unverified cannot be made primary; another account's verified address
    // is a named conflict; a malformed one never gets that far.
    expect(
      at(
        "/api/prohibitorum/accounts/{id}/emails/{emailId}/primary",
        { id: 3, emailId: row.id },
        current,
      ),
    ).toEqual({
      kind: "error",
      status: 409,
      code: "email_not_verified_for_primary",
    });
    expect(
      at("/api/prohibitorum/accounts/{id}/emails", { id: 3 }, current, "POST", {
        address: "admin@example.com",
        verified: true,
      }),
    ).toEqual({ kind: "error", status: 409, code: "email_taken" });
    expect(
      at("/api/prohibitorum/accounts/{id}/emails", { id: 3 }, current, "POST", {
        address: "bad",
        verified: true,
      }),
    ).toEqual({ kind: "error", status: 422, code: "email_invalid" });
  });

  it("deletes an account's primary and promotes the earliest verified remainder", () => {
    const current = writes();
    const url = "http://localhost/api/prohibitorum/accounts/1/emails";
    const list = "/api/prohibitorum/accounts/{id}/emails";
    const rows = () => rowsOf(read(list, current, url));
    const primary = rows().find((row) => row.primary);

    const deleted = at(
      "/api/prohibitorum/accounts/{id}/emails/{emailId}",
      { id: 1, emailId: primary?.id ?? 0 },
      current,
      "DELETE",
    );
    expect(deleted).toMatchObject({ kind: "empty", status: 204 });
    expect(rows().map((row) => [row.address, row.primary])).toEqual([
      ["team@example.com", true],
      ["spare@example.com", false],
    ]);
  });

  it("flips the mail settings and the delivery flag with the one panel switch", () => {
    const configured = read("/api/prohibitorum/admin/settings/mail", config());
    expect(bodyOf(configured)).toEqual({
      configured: true,
      host: "smtp.example.test",
      port: 587,
      security: "starttls",
      from: "no-reply@example.com",
    });
    const off = config((draft) => {
      draft.instance.smtpConfigured = false;
    });
    expect(bodyOf(read("/api/prohibitorum/admin/settings/mail", off))).toEqual({
      configured: false,
    });
    expect(bodyOf(read(meEmails, off))).toMatchObject({
      deliveryAvailable: false,
    });
  });

  it("sends a test mail once, rate-limits the next, and refuses without a server", () => {
    const path = "/api/prohibitorum/admin/settings/mail/test";
    const current = writes();
    expect(
      call("POST", path, current, { to: "admin@example.com" }),
    ).toMatchObject({ kind: "json", body: { sent: true } });
    // A recipient the server rejects answers as a failed send; the limiter
    // counts only sends it accepted.
    expect(
      call("POST", path, current, { to: "fail@example.com" }),
    ).toMatchObject({
      kind: "error",
      status: 502,
      code: "email_delivery_failed",
    });
    expect(
      call("POST", path, current, { to: "admin@example.com" }),
    ).toMatchObject({
      kind: "error",
      status: 429,
      code: "rate_limited",
      details: { retryAfterSeconds: 60 },
    });
    expect(call("POST", path, current, { to: "not-an-address" })).toMatchObject(
      { kind: "error", status: 422, code: "email_invalid" },
    );

    const off = config((draft) => {
      draft.writes = true;
      draft.instance.smtpConfigured = false;
    });
    expect(call("POST", path, off, { to: "admin@example.com" })).toEqual({
      kind: "error",
      status: 409,
      code: "email_delivery_unavailable",
    });
  });
});
