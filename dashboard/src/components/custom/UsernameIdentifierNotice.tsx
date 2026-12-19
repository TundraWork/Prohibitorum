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
            A username may be reused by a new account
          </Trans>
        </SurfaceAlert.Title>
        <SurfaceAlert.Description>
          <Trans id="principal-source.username.warning.body">
            When an account is deleted, its username becomes available for new
            accounts to register. If a new account registers the same username,
            this application will identify it as the original user. We recommend
            identifying users by account ID, which never changes.
          </Trans>
        </SurfaceAlert.Description>
      </SurfaceAlert.Content>
    </SurfaceAlert>
  );
}
