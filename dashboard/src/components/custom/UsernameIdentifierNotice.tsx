import { Trans } from "@lingui/react/macro";
import { SurfaceAlert } from "@/components/custom/SurfaceAlert";

/**
 * Shown beside a field that makes an application know people by username,
 * while it is set that way (the forward-auth `Remote-User`, the OIDC subject
 * source).
 *
 * Deleting an account frees its username, and a later account can register
 * it; an application that keys its users on the username then hands the new
 * account the earlier user's data and permissions. The account ID never
 * changes, so the notice names it as the choice that avoids this.
 */
export function UsernameIdentifierNotice() {
  return (
    <SurfaceAlert status="warning">
      <SurfaceAlert.Indicator />
      <SurfaceAlert.Content>
        <SurfaceAlert.Title>
          <Trans id="principal-source.username.warning.title">
            A deleted account's username can be registered again
          </Trans>
        </SurfaceAlert.Title>
        <SurfaceAlert.Description>
          <Trans id="principal-source.username.warning.body">
            Deleting an account frees its username for a later account. The
            application then treats that account as the earlier user, with the
            earlier user's data and permissions. The account ID never changes
            and does not have this problem.
          </Trans>
        </SurfaceAlert.Description>
      </SurfaceAlert.Content>
    </SurfaceAlert>
  );
}
