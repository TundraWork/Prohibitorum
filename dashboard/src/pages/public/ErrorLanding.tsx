import { Trans, useLingui } from "@lingui/react/macro";
import { useQuery, useSuspenseQuery } from "@tanstack/react-query";
import { useNavigate, useRouter } from "@tanstack/react-router";
import { describeErrorLanding, landingAccountCondition } from "@/api/errors";
import {
  browserAccountsQueryOptions,
  publicFederationProvidersQueryOptions,
  sessionQueryOptions,
} from "@/api/queries";
import { followRedirect, isSitePath, sitePathOf } from "@/app/redirect";
import { AccountLimitAlert } from "@/components/custom/AccountLimitAlert";
import { AppStrip } from "@/components/custom/AppStrip";
import { Button } from "@/components/custom/Button";
import { useInstanceBranding } from "@/components/custom/instance-branding";
import { useReturnToApplication } from "@/components/custom/LoginShell";
import { PublicStep } from "@/components/custom/PublicStep";
import { ReferenceLine } from "@/components/custom/ReferenceLine";
import { SurfaceAlert } from "@/components/custom/SurfaceAlert";
import { Route } from "@/routes/_public.error";

/**
 * A flow the server could not continue, in the shape of a public page that
 * failed to load: what happened, a reference an administrator can look up,
 * and one way out. Text from the link is never shown, because anyone can
 * write a link: not `error_description`, and not an application's or a
 * provider's name. The application is named from the address the flow started
 * from and the provider from its slug, both as the server knows them.
 */
export function ErrorLandingPage() {
  const search = Route.useSearch();
  const { data: session } = useSuspenseQuery(sessionQueryOptions());
  const { name: instance } = useInstanceBranding();
  const { i18n } = useLingui();
  const router = useRouter();
  const navigate = useNavigate();

  const { data: providers } = useQuery({
    ...publicFederationProvidersQueryOptions(),
    enabled: search.federation !== undefined,
  });
  const federationName = providers?.find(
    (provider) => provider.slug === search.federation,
  )?.displayName;
  const message = describeErrorLanding({
    code: search.error,
    reason: search.reason,
    federationName,
    instance,
  });
  const ref = search.ref;
  // A failure on the way to an application names it as the sign-in page
  // did, icon and all, when the address it started from says which one.
  // Otherwise the page names no application.
  const application = useReturnToApplication(search.return_to);
  const app = application?.label;
  // Two failures carry the address the flow started from, because running it
  // again is the one remedy: a transient authorize failure, and a denial an
  // administrator can lift while the user waits. Only an address the denial
  // could restart — an authorize request or a require-identity entry, in
  // either shape — turns the way out into a retry; every other code keeps the
  // go-back link a server-validated return_to offers.
  //
  // That return_to comes only from a provider sign-in that failed, and going
  // back means going back to that sign-in, with the address it was headed
  // for. Following the address itself would open it as an account the
  // browser already holds, when the reader was signing in another one.
  const retryTo = retryAddress(search.error, search.reason, search.return_to);
  const back =
    retryTo === undefined && isSitePath(search.return_to)
      ? search.return_to
      : undefined;
  const deniedRetry =
    retryTo !== undefined && search.reason === "app_access_denied";
  // A sign-in stopped at the limit lists the accounts while the browser is
  // still full; once one has signed out, the notice gives way to signing in
  // again, as the sign-in page goes back to its form.
  const limitCondition =
    landingAccountCondition(search) === "account_limit_reached";
  const { data: browserAccounts } = useQuery({
    ...browserAccountsQueryOptions(),
    enabled: limitCondition,
  });
  const atLimit =
    limitCondition &&
    (browserAccounts === undefined ||
      browserAccounts.accounts.length >= browserAccounts.limit);
  const belowLimit = limitCondition && !atLimit;

  return (
    <PublicStep
      strip={
        application ? (
          <AppStrip
            lead={<Trans id="login.signing_in_to">You're signing in to</Trans>}
            name={application.label}
            host={application.host}
            iconUrl={application.iconUrl}
          />
        ) : undefined
      }
      title={
        search.reason === "app_access_denied" && app ? (
          <Trans id="error_page.title.denied">
            You don't have access to {app}
          </Trans>
        ) : (
          <Trans id="error_page.title">Unable to continue</Trans>
        )
      }
      actions={
        <PublicStep.Actions>
          {retryTo !== undefined ? (
            <Button
              onClick={() => void followRedirect(router, retryTo)}
              variant="outline"
              size="lg"
            >
              <Trans id="route.retry">Try again</Trans>
            </Button>
          ) : belowLimit ? (
            <Button
              onClick={() =>
                navigate({
                  to: "/login",
                  search: {
                    add: "1",
                    return_to: isSitePath(search.return_to)
                      ? search.return_to
                      : undefined,
                    u: undefined,
                  },
                })
              }
              size="lg"
            >
              <Trans id="error_page.sign_in">Sign in</Trans>
            </Button>
          ) : back ? (
            <Button
              onClick={() =>
                navigate({
                  to: "/login",
                  search: { return_to: back, u: undefined },
                })
              }
              variant="outline"
              size="lg"
            >
              <Trans id="error_page.back">Go back</Trans>
            </Button>
          ) : session ? (
            <Button
              onClick={() => navigate({ to: "/" })}
              variant="outline"
              size="lg"
            >
              <Trans id="error_page.account">Go to my account</Trans>
            </Button>
          ) : (
            <Button
              onClick={() => navigate({ to: "/login" })}
              variant="outline"
              size="lg"
            >
              <Trans id="error_page.sign_in">Sign in</Trans>
            </Button>
          )}
        </PublicStep.Actions>
      }
    >
      {atLimit ? (
        // The accounts are listed so one can be signed out here (mockup C).
        <AccountLimitAlert />
      ) : belowLimit ? (
        <SurfaceAlert status="accent">
          <SurfaceAlert.Indicator />
          <SurfaceAlert.Content>
            <SurfaceAlert.Title>
              <Trans id="error_page.limit_cleared">
                Another account can sign in on this browser now.
              </Trans>
            </SurfaceAlert.Title>
          </SurfaceAlert.Content>
        </SurfaceAlert>
      ) : (
        <SurfaceAlert status="danger">
          <SurfaceAlert.Indicator />
          <SurfaceAlert.Content>
            <SurfaceAlert.Title>{i18n._(message)}</SurfaceAlert.Title>
            {deniedRetry && (
              <SurfaceAlert.Description>
                <Trans id="error_page.denied.retry_hint">
                  An administrator hasn't granted you access yet. Once access is
                  granted, you can try again.
                </Trans>
              </SurfaceAlert.Description>
            )}
          </SurfaceAlert.Content>
        </SurfaceAlert>
      )}
      {ref && <ReferenceLine reference={ref} />}
    </PublicStep>
  );
}

/**
 * The address a denial or a transient authorize failure left to run again,
 * when the link carries one this site can offer. A denial names the flow it
 * stopped — an authorize request, a require-identity entry (either shape) or
 * a SAML request — while a transient failure only re-runs an authorize
 * request. Anything else is not a re-run this page offers.
 */
function retryAddress(
  error: string | undefined,
  reason: string | undefined,
  returnTo: string | undefined,
): string | undefined {
  if (returnTo === undefined) return undefined;
  if (reason === "app_access_denied") {
    const path = sitePathOf(returnTo);
    if (path === undefined) return undefined;
    const pathname = path.split("?")[0];
    return path.startsWith("/oauth/authorize") ||
      path.startsWith("/api/prohibitorum/require-identity") ||
      pathname === "/saml/sso" ||
      pathname === "/saml/sso/init"
      ? path
      : undefined;
  }
  if (error === "server_error" && returnTo.startsWith("/oauth/authorize")) {
    return sitePathOf(returnTo);
  }
  return undefined;
}
