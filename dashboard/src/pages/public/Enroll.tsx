import { msg } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { browserSupportsWebAuthn } from "@simplewebauthn/browser";
import {
  useMutation,
  useQuery,
  useQueryClient,
  useSuspenseQuery,
} from "@tanstack/react-query";
import { useRouter } from "@tanstack/react-router";
import { type ReactNode, useEffect, useRef, useState } from "react";
import { generateTotpSecret } from "@/api/auth";
import type { EnrollmentPreview } from "@/api/enrollment";
import { ApiError, isCancellation } from "@/api/errors";
import {
  enrollPasskeyMutationOptions,
  enrollPasswordTotpMutationOptions,
  startInviteFederationMutationOptions,
} from "@/api/mutations";
import {
  browserAccountsQueryOptions,
  clearSessionQueries,
  enrollmentQueryOptions,
} from "@/api/queries";
import type { EnrollmentAccountFields, SignedInAccount } from "@/api/raw-paths";
import { afterSignIn } from "@/app/account-sync";
import { loadDocument } from "@/app/load-document";
import { withInlineReport } from "@/app/query-client";
import { followRedirect } from "@/app/redirect";
import { usePageRestore } from "@/app/use-page-restore";
import { AccountLimitAlert } from "@/components/custom/AccountLimitAlert";
import { Button } from "@/components/custom/Button";
import { EntityAvatar } from "@/components/custom/EntityAvatar";
import { ReadOnlyField } from "@/components/custom/FormFields";
import { useInstanceBranding } from "@/components/custom/instance-branding";
import { OrSeparator } from "@/components/custom/OrSeparator";
import { PasskeyButton } from "@/components/custom/PasskeyButton";
import { ProviderGrid } from "@/components/custom/ProviderGrid";
import { PublicStep } from "@/components/custom/PublicStep";
import { applyServerError, type ServerFieldMap } from "@/forms/server-errors";
import { useAppForm } from "@/forms/use-app-form";
import {
  failedField,
  PasswordTotpSetup,
} from "@/pages/public/enroll/PasswordTotpSetup";
import { Route } from "@/routes/_public.enroll.$token";

type AccountField = "username" | "displayName";

/** What a finished enrollment answers: where the new account goes, and which it is. */
type Completion = { redirect?: string; account?: SignedInAccount } | undefined;

const accountFields: ServerFieldMap<AccountField> = {
  locations: { username: "username", displayName: "displayName" },
  codes: {
    username_taken: "username",
    invalid_username: "username",
    username_immutable: "username",
    invalid_display_name: "displayName",
  },
};

/** The account field a failed request belongs on, when it belongs on one. */
function accountFieldFor(error: unknown): AccountField | undefined {
  if (!(error instanceof ApiError) || error.code === undefined) return;
  if (error.code === "validation_failed") {
    const location = error.details?.location;
    return typeof location === "string" &&
      Object.hasOwn(accountFields.locations, location)
      ? accountFields.locations[location]
      : undefined;
  }
  return Object.hasOwn(accountFields.codes, error.code)
    ? accountFields.codes[error.code]
    : undefined;
}

const usernameRequired = msg({
  id: "enroll.username.required",
  message: "Enter a username.",
});
const displayNameInvalid = msg({
  id: "enroll.display_name.invalid",
  message: "Enter a display name of 1–128 characters.",
});

/**
 * Creating an account from an enrollment link, or setting up a new sign-in
 * for the account a reset names. The first step says what the link is for,
 * asks for the account's names where the reader chooses them, and offers the
 * ways to sign in the link allows: a passkey, a password and an
 * authenticator, or an upstream provider.
 *
 * The steps are the page's own state rather than routes: nothing is saved
 * until the last request, so a reload starting over is right. The first step
 * stays mounted while the password and authenticator are set, which keeps
 * its fields, and a name the server turns down there comes back to it.
 */
export function EnrollPage() {
  const { token } = Route.useParams();
  const { data: preview } = useSuspenseQuery(enrollmentQueryOptions(token));
  // The preview says whether the browser was full when the link was opened;
  // the list says when an account signed out since.
  const { data: browserAccounts } = useQuery(browserAccountsQueryOptions());
  const atLimit =
    preview.atLimit &&
    (browserAccounts === undefined ||
      browserAccounts.accounts.length >= browserAccounts.limit);
  const router = useRouter();
  const completed = useRef<Completion>(undefined);
  const { t, i18n } = useLingui();
  const { name: instance } = useInstanceBranding();
  const queryClient = useQueryClient();
  const passkey = useMutation(
    withInlineReport(
      enrollPasskeyMutationOptions(token),
      (error) => accountFieldFor(error) !== undefined,
    ),
  );
  const passwordTotp = useMutation(
    withInlineReport(
      enrollPasswordTotpMutationOptions(token),
      (error) =>
        accountFieldFor(error) !== undefined ||
        failedField(error) !== undefined,
    ),
  );
  // The provider's address comes from a request, which binds the upstream
  // sign-in to this browser.
  const startFederation = useMutation(
    startInviteFederationMutationOptions(token),
  );
  const federationAddress = (slug: string) => startFederation.mutateAsync(slug);
  const [mode, setMode] = useState<"choose" | "password-totp">("choose");
  // Kept across leaving and coming back to the password setup, so the
  // authenticator the reader already added still matches.
  const [secret] = useState(() => generateTotpSecret());
  // Bumped on every return to the first step, so its title takes focus again.
  const [returns, setReturns] = useState(0);
  const [leaving, setLeaving] = useState(false);
  // A provider button has sent the page to the provider.
  const [federating, setFederating] = useState(false);
  // "Use a different profile" has sent the page back to the provider.
  const [changingProfile, setChangingProfile] = useState(false);
  usePageRestore(() => setChangingProfile(false));
  const focusField = useRef<AccountField>(undefined);
  const fieldsRef = useRef<HTMLDivElement>(null);

  const bound = preview.expectedUpstreamIdpSlug;
  const boundProvider = preview.providers.find(
    (provider) => provider.slug === bound,
  );
  const verified = preview.verifiedIdentity;
  const reset = preview.intent === "reset";
  // A verified snapshot replaces the provider step; the account fields stay
  // unless the invite fixed a username.
  const asksNames =
    !reset && (verified !== undefined || boundProvider === undefined);
  const supported = window.isSecureContext && browserSupportsWebAuthn();
  const allowsPasswordTotp = preview.allowedMethods.includes("password_totp");

  const form = useAppForm({
    defaultValues: {
      username: preview.username ?? "",
      displayName: preview.verifiedIdentity?.displayName ?? "",
    },
    onSubmit: async ({ value }) => {
      // Without passkeys the password setup is the form's submit button.
      if (!supported) {
        if (allowsPasswordTotp) setMode("password-totp");
        return;
      }
      try {
        await finish(await passkey.mutateAsync(accountValues(value)));
      } catch (error) {
        if (!isCancellation(error)) markField(error);
      }
    },
  });

  function accountValues(value: {
    username: string;
    displayName: string;
  }): EnrollmentAccountFields | undefined {
    if (!asksNames) return undefined;
    return { username: value.username, displayName: value.displayName };
  }

  /** Marks a failure on its field; anything else the toast has reported. */
  function markField(error: unknown): boolean {
    const field = accountFieldFor(error);
    if (field === undefined) return false;
    applyServerError(form, error, accountFields);
    return true;
  }

  /** The page's title, which also names its form. */
  function enrollTitle(): string {
    switch (preview.intent) {
      case "bootstrap":
        return t({
          id: "enroll.title.bootstrap",
          message: "Create the administrator account",
        });
      case "reset": {
        const displayName = preview.target?.displayName ?? "";
        return t({
          id: "enroll.title.reset",
          message: `Set up a new sign-in for ${displayName}`,
        });
      }
      default:
        return t({
          id: "enroll.title.create",
          message: "Create your account",
        });
    }
  }

  /**
   * The new account joins the browser's others; the server says where it
   * goes, with its `u` when there are others.
   */
  async function finish(result: Completion) {
    setLeaving(true);
    await clearSessionQueries(queryClient);
    await afterSignIn(queryClient, result?.account);
    await followRedirect(router, result?.redirect ?? "/");
  }

  function backToChoice(field?: AccountField) {
    focusField.current = field;
    setReturns((count) => count + 1);
    setMode("choose");
  }

  // The fields are hidden until the first step is back in view, and a hidden
  // field does not take focus.
  useEffect(() => {
    if (mode !== "choose" || focusField.current === undefined) return;
    const name = focusField.current;
    focusField.current = undefined;
    fieldsRef.current
      ?.querySelector<HTMLInputElement>(`input[name="${name}"]`)
      ?.focus();
  }, [mode]);

  async function choosePasswordTotp() {
    await form.validateAllFields("submit");
    if (!form.state.isFieldsValid) {
      fieldsRef.current
        ?.querySelector<HTMLInputElement>('input[aria-invalid="true"]')
        ?.focus();
      return;
    }
    setMode("password-totp");
  }

  const expires = (
    <span className="whitespace-nowrap">
      {new Intl.DateTimeFormat(i18n.locale, { dateStyle: "medium" }).format(
        new Date(preview.expiresAt),
      )}
    </span>
  );
  const accountName = reset
    ? (preview.target?.username ?? "")
    : form.state.values.username;
  const passkeyPending = passkey.isPending || leaving;
  const busy = passkeyPending || federating || changingProfile;
  const title = enrollTitle();

  // Nothing is used up meanwhile: once an account here signs out, the same
  // link goes on (mockup C).
  if (atLimit) {
    return (
      <PublicStep title={title}>
        <AccountLimitAlert />
      </PublicStep>
    );
  }

  return (
    <>
      {mode === "password-totp" && (
        <PasswordTotpSetup
          accountName={accountName}
          secret={secret}
          onBack={() => backToChoice()}
          submit={async ({ password, secretBase32, code }) => {
            const result = await passwordTotp.mutateAsync({
              ...accountValues(form.state.values),
              password,
              secret_base32: secretBase32,
              code,
            });
            completed.current = result;
            return result.recoveryCodes;
          }}
          onSubmitError={(error) => {
            const field = accountFieldFor(error);
            if (field === undefined) return false;
            markField(error);
            backToChoice(field);
            return true;
          }}
          onDone={() => finish(completed.current)}
        />
      )}
      <div hidden={mode !== "choose"}>
        <form.AppForm>
          <form.Form label={title}>
            <PublicStep
              titleKey={`choose-${returns}`}
              title={title}
              description={
                <EnrollDescription
                  preview={preview}
                  instance={instance}
                  expires={expires}
                />
              }
              actions={
                boundProvider && !verified ? (
                  <ProviderGrid
                    providers={[boundProvider]}
                    href={(provider) => federationAddress(provider.slug)}
                    onLeavingChange={setFederating}
                  />
                ) : (
                  <div className="flex flex-col gap-5">
                    <PublicStep.Actions>
                      {/* Enter submits with the first enabled submit button,
                            so without passkeys the password setup takes it. */}
                      <PasskeyButton
                        type={supported ? "submit" : "button"}
                        supported={supported}
                        isPending={passkeyPending}
                        isDisabled={busy && !passkeyPending}
                      >
                        <Trans id="enroll.passkey">Create a passkey</Trans>
                      </PasskeyButton>
                      {allowsPasswordTotp && (
                        <Button
                          type={supported ? "button" : "submit"}
                          disabled={busy}
                          onClick={
                            supported
                              ? () => void choosePasswordTotp()
                              : undefined
                          }
                          variant="outline"
                          size="lg"
                          className="w-full"
                        >
                          <Trans id="enroll.use_password_totp">
                            Use a password and an authenticator instead
                          </Trans>
                        </Button>
                      )}
                      {verified && (
                        <Button
                          pending={changingProfile}
                          disabled={busy && !changingProfile}
                          onClick={() => {
                            if (busy) return;
                            setChangingProfile(true);
                            federationAddress(verified.providerSlug).then(
                              loadDocument,
                              () => setChangingProfile(false),
                            );
                          }}
                          variant="ghost"
                          size="lg"
                          className="w-full"
                        >
                          <Trans id="enroll.change_profile">
                            Use a different profile
                          </Trans>
                        </Button>
                      )}
                    </PublicStep.Actions>
                    {!verified && preview.providers.length > 0 && (
                      <div className="flex flex-col gap-3">
                        <OrSeparator
                          label={
                            <Trans id="enroll.or_continue">
                              or continue with
                            </Trans>
                          }
                        />
                        <ProviderGrid
                          providers={preview.providers}
                          href={(provider) => federationAddress(provider.slug)}
                          disabled={passkeyPending}
                          onLeavingChange={setFederating}
                        />
                      </div>
                    )}
                  </div>
                )
              }
            >
              {boundProvider && !verified && (
                <p className="text-sm">
                  <BoundInvitation name={boundProvider.displayName} />
                </p>
              )}
              {verified && <VerifiedIdentitySummary preview={preview} />}
              {asksNames && (
                <div ref={fieldsRef} className="flex flex-col gap-3">
                  {preview.username ? (
                    <ReadOnlyField
                      label={<Trans id="enroll.username">Username</Trans>}
                      value={preview.username}
                      isMonospace
                      size="lg"
                    />
                  ) : (
                    <form.AppField
                      name="username"
                      validators={{
                        onBlur: ({ value }) =>
                          value.length > 0 ? undefined : usernameRequired,
                      }}
                    >
                      {(field) => (
                        <field.FormField
                          label={<Trans id="enroll.username">Username</Trans>}
                          autoComplete="username"
                          autoCapitalize="none"
                          spellCheck={false}
                          isDisabled={busy}
                          size="lg"
                        />
                      )}
                    </form.AppField>
                  )}
                  <form.AppField
                    name="displayName"
                    validators={{
                      onBlur: ({ value }) => {
                        const length = [...value].length;
                        return length > 0 && length <= 128
                          ? undefined
                          : displayNameInvalid;
                      },
                    }}
                  >
                    {(field) => (
                      <field.FormField
                        label={
                          <Trans id="enroll.display_name">Display name</Trans>
                        }
                        autoComplete="name"
                        isDisabled={busy}
                        size="lg"
                      />
                    )}
                  </form.AppField>
                </div>
              )}
            </PublicStep>
          </form.Form>
        </form.AppForm>
      </div>
    </>
  );
}

function BoundInvitation({ name }: { name: string }) {
  return (
    <Trans id="enroll.bound">
      This invitation requires the account to be created through {name}.
    </Trans>
  );
}

/** The verified-identity bar: who the invitee proved they are, and to whom. */
function VerifiedIdentitySummary({ preview }: { preview: EnrollmentPreview }) {
  const verified = preview.verifiedIdentity;
  if (verified === undefined) return null;
  return (
    <p className="flex items-center gap-3 rounded-lg bg-muted px-3 py-2 text-sm">
      <EntityAvatar
        size="md"
        shape="round"
        iconUrl={verified.avatarUrl}
        name={verified.displayName}
      />
      <span className="min-w-0">
        <Trans id="enroll.verified_identity">
          Verified as {verified.displayName} by {verified.providerDisplayName}
        </Trans>
      </span>
    </p>
  );
}

function EnrollDescription({
  preview,
  instance,
  expires,
}: {
  preview: EnrollmentPreview;
  instance: string;
  expires: ReactNode;
}): ReactNode {
  switch (preview.intent) {
    case "bootstrap":
      return (
        <Trans id="enroll.description.bootstrap">
          This is the first account on {instance}.
        </Trans>
      );
    case "invite":
      if (preview.verifiedIdentity) {
        return (
          <Trans id="enroll.description.verified">
            Your identity is verified. Choose a username, then set up how you'll
            sign in.
          </Trans>
        );
      }
      return (
        <Trans id="enroll.description.invite">
          You've been invited to {instance}. This link works until {expires}.
        </Trans>
      );
    case "reset": {
      const username = preview.target?.username ?? "";
      return (
        <>
          <Trans id="enroll.description.reset">
            You can use the new sign-in method as soon as it's set up.
          </Trans>
          <span className="block">@{username}</span>
        </>
      );
    }
  }
}
