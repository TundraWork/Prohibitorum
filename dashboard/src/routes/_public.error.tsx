import { createFileRoute } from "@tanstack/react-router";
import { z } from "zod";
import { landingAccountCondition } from "@/api/errors";
import {
  browserAccountsQueryOptions,
  publicFederationProvidersQueryOptions,
  sessionQueryOptions,
} from "@/api/queries";
import { optionalSearchText } from "@/app/search-params";
import { ErrorLandingPage } from "@/pages/public/ErrorLanding";

/**
 * Where the server sends the browser when a sign-in, an OIDC authorization or
 * a SAML request cannot go on. Every value is optional and written by whoever
 * built the link, so the page only describes what it recognises, and names an
 * application or a provider only as the server knows it: the application from
 * `return_to`, the provider from its slug in `federation`.
 */
export const Route = createFileRoute("/_public/error")({
  validateSearch: z.object({
    error: optionalSearchText(),
    reason: optionalSearchText(),
    federation: optionalSearchText(),
    ref: optionalSearchText(),
    return_to: optionalSearchText(),
  }),
  loaderDeps: ({ search }) => ({
    limited: landingAccountCondition(search) === "account_limit_reached",
    federation: search.federation !== undefined,
  }),
  // The way out depends on whether anyone is signed in; a sign-in stopped
  // at the account limit lists the accounts; a failure that names a provider
  // needs the provider list.
  loader: ({ context: { queryClient }, deps }) =>
    Promise.all([
      queryClient.ensureQueryData(sessionQueryOptions()),
      deps.limited
        ? queryClient.ensureQueryData(browserAccountsQueryOptions())
        : undefined,
      // The provider's name is looked up before the message is drawn; a
      // failed lookup leaves the message unnamed rather than the page broken.
      deps.federation
        ? queryClient
            .ensureQueryData(publicFederationProvidersQueryOptions())
            .catch(() => undefined)
        : undefined,
    ]),
  component: ErrorLandingPage,
});
