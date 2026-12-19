import { describe, expect, it } from "vitest";
import {
  absoluteHttpUrlProblem,
  addressInvalid,
  aliasListProblem,
  isIdentityScopeSlug,
  removedScopes,
  scopeFormValue,
  uriListProblem,
} from "@/pages/admin/oidc-applications/oidc-validation";

/**
 * These rules are the only check any of these values gets before a client
 * tries to sign in with them. The cases below are the "nearly right" ones: an
 * address pasted with a trailing space, the same callback twice, a record
 * saved before `openid` was required.
 */
describe("scope form value", () => {
  it("adds openid when the saved record lacks it", () => {
    expect(scopeFormValue(["profile", "email"])).toEqual([
      "openid",
      "profile",
      "email",
    ]);
    expect(scopeFormValue([])).toEqual(["openid"]);
  });

  it("drops scopes the instance does not know", () => {
    expect(scopeFormValue(["openid", "phone", "groups"])).toEqual([
      "openid",
      "groups",
    ]);
  });

  it("follows the vocabulary's order, not the saved one", () => {
    expect(scopeFormValue(["groups", "email", "openid"])).toEqual([
      "openid",
      "email",
      "groups",
    ]);
  });

  it("keeps saved provider identity scopes after the fixed ones, even for a provider that is gone", () => {
    expect(
      scopeFormValue([
        "identity:vrchat",
        "groups",
        "identity:gone",
        "identity:",
      ]),
    ).toEqual(["openid", "groups", "identity:vrchat", "identity:gone"]);
  });
});

describe("removed scopes", () => {
  it("names the saved scopes the new set lacks, in saved order", () => {
    expect(
      removedScopes(["openid", "groups", "email"], ["openid", "email"]),
    ).toEqual(["groups"]);
    expect(removedScopes(["openid"], ["openid", "profile"])).toEqual([]);
  });

  it("counts a saved scope the checkboxes never drew", () => {
    // "phone" is not in the vocabulary, so the form cannot hold it and the save
    // drops it; the confirmation has to name it.
    const saved = ["openid", "phone"];
    expect(removedScopes(saved, scopeFormValue(saved))).toEqual(["phone"]);
  });
});

describe("address", () => {
  it("accepts absolute http and https addresses, loopback included", () => {
    expect(
      absoluteHttpUrlProblem("https://app.example.com/callback"),
    ).toBeUndefined();
    expect(
      absoluteHttpUrlProblem("http://127.0.0.1:8400/callback"),
    ).toBeUndefined();
  });

  it("refuses a relative address, another scheme or credentials", () => {
    expect(absoluteHttpUrlProblem("/callback")).toBe(addressInvalid);
    expect(absoluteHttpUrlProblem("app://callback")).toBe(addressInvalid);
    expect(absoluteHttpUrlProblem("https://user:pw@app.example.com/")).toBe(
      addressInvalid,
    );
  });
});

describe("address list", () => {
  it("accepts distinct, usable addresses and an empty list", () => {
    expect(
      uriListProblem([
        "https://app.example.com/callback",
        "http://127.0.0.1:8400/callback",
      ]),
    ).toBeUndefined();
    expect(uriListProblem([])).toBeUndefined();
  });

  it("refuses an empty row", () => {
    expect(uriListProblem(["https://a.example/cb", ""])?.index).toBe(1);
    expect(uriListProblem(["   "])?.message.id).toBe(
      "admin.oidc-apps.uri.required",
    );
  });

  it("refuses spaces at either end rather than trimming them", () => {
    expect(uriListProblem([" https://a.example/cb"])?.message.id).toBe(
      "admin.oidc-apps.uri.spaces",
    );
    expect(uriListProblem(["https://a.example/cb "])?.message.id).toBe(
      "admin.oidc-apps.uri.spaces",
    );
  });

  it("refuses an address that is not absolute http or https", () => {
    expect(uriListProblem(["https://a.example/cb", "a.example/cb"])).toEqual({
      index: 1,
      message: addressInvalid,
    });
  });

  it("refuses a fragment or a wildcard host, which the server refuses", () => {
    for (const row of ["https://a.example/cb#frag", "https://a.example/cb#"]) {
      expect(uriListProblem([row])?.message.id).toBe(
        "admin.oidc-apps.uri.fragment",
      );
    }
    // Chromium hands the * back as %2A.
    for (const row of [
      "https://*.example.com/cb",
      "https://%2A.example.com/cb",
    ]) {
      expect(uriListProblem([row])?.message.id).toBe(
        "admin.oidc-apps.uri.wildcard",
      );
    }
    expect(uriListProblem(["https://a.example/cb?x=*"])).toBeUndefined();
  });

  it("refuses the same address twice, naming the later row", () => {
    expect(
      uriListProblem([
        "https://a.example/cb",
        "https://b.example/cb",
        "https://a.example/cb",
      ]),
    ).toMatchObject({
      index: 2,
      message: { id: "admin.oidc-apps.uri.duplicate" },
    });
  });

  it("reports the first problem only", () => {
    expect(uriListProblem(["nope", ""])).toEqual({
      index: 0,
      message: addressInvalid,
    });
  });
});

describe("claim aliases", () => {
  const alias = (name: string) => ({ name, source: "name" });

  it("accepts identifier-shaped names", () => {
    expect(aliasListProblem([alias("team"), alias("_nick2")])).toBeUndefined();
  });

  it("refuses a name with spaces at either end rather than trimming it", () => {
    expect(aliasListProblem([alias(" team")])).toMatchObject({
      index: 0,
      field: "name",
      message: { id: "admin.oidc-apps.alias.name.invalid" },
    });
    expect(aliasListProblem([alias("team ")])?.message.id).toBe(
      "admin.oidc-apps.alias.name.invalid",
    );
  });

  it("refuses an empty, reserved, overlong or repeated name", () => {
    expect(aliasListProblem([alias("")])?.message.id).toBe(
      "admin.oidc-apps.alias.name.required",
    );
    expect(aliasListProblem([alias("sub")])?.message.id).toBe(
      "admin.oidc-apps.alias.name.reserved",
    );
    // The claims that say who the user is or what they may do are reserved
    // as well, so an alias cannot replace them.
    for (const name of [
      "email",
      "email_verified",
      "preferred_username",
      "username",
      "role",
      "groups",
      "attributes",
    ]) {
      expect(aliasListProblem([alias(name)])?.message.id).toBe(
        "admin.oidc-apps.alias.name.reserved",
      );
    }
    expect(aliasListProblem([alias("a".repeat(65))])?.message.id).toBe(
      "admin.oidc-apps.alias.name.invalid",
    );
    expect(aliasListProblem([alias("team"), alias("team")])).toMatchObject({
      index: 1,
      message: { id: "admin.oidc-apps.alias.name.duplicate" },
    });
  });
});

describe("identity scope slugs", () => {
  it("accepts the slugs the server accepts, and nothing else", () => {
    for (const slug of ["vrchat", "corp-sso", "corp_sso", "my.idp"]) {
      expect(isIdentityScopeSlug(slug)).toBe(true);
    }
    for (const slug of ["", "-", "VRChat", "a/b", "a b", "a:b"]) {
      expect(isIdentityScopeSlug(slug)).toBe(false);
    }
  });
});
