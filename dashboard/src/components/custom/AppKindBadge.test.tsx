import { I18nProvider } from "@lingui/react";
import { render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it } from "vitest";
import { AppKindBadge } from "@/components/custom/app-kind";
import { i18n } from "@/i18n";

beforeEach(() => i18n.activate("en"));

describe("AppKindBadge", () => {
  it.each([
    ["oidc", "OIDC"],
    ["saml", "SAML"],
    ["forward_auth", "Forward auth"],
  ] as const)("names %s", (kind, name) => {
    const { container } = render(
      <I18nProvider i18n={i18n}>
        <AppKindBadge kind={kind} />
      </I18nProvider>,
    );
    expect(screen.getByText(name)).toBeInTheDocument();
    // Inside a checkbox label, so nothing in it may take focus or press.
    expect(screen.queryByRole("button")).not.toBeInTheDocument();
    expect(
      container.querySelector(
        "button, a[href], input, [tabindex], [role='button']",
      ),
    ).toBeNull();
  });
});
