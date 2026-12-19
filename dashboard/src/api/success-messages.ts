import { msg } from "@lingui/core/macro";

/**
 * What the console says once a write has gone through.
 *
 * Each mutation that changes something without showing a result of its own
 * carries the line that matches it as `meta.success`, and the query client
 * turns it into a toast. A write that answers with something to read — new
 * recovery codes, a token, a registration link — says nothing here: what it
 * reveals is the confirmation.
 */
export const successMessage = {
  renamePasskey: msg({
    id: "success.passkey.renamed",
    message: "Passkey renamed",
  }),
  addPasskey: msg({ id: "success.passkey.added", message: "Passkey added" }),
  removePasskey: msg({
    id: "success.passkey.removed",
    message: "Passkey removed",
  }),
  saveDisplayName: msg({
    id: "success.display-name.saved",
    message: "Display name saved",
  }),
  updateAvatar: msg({
    id: "success.avatar.updated",
    message: "Avatar updated",
  }),
  uploadAvatar: msg({
    id: "success.avatar.uploaded",
    message: "Picture uploaded. Select it to use it as your avatar.",
  }),
  removeAvatarUpload: msg({
    id: "success.avatar.upload-removed",
    message: "Uploaded picture removed",
  }),
  removeAppAccess: msg({
    id: "success.app.access-removed",
    message: "Access removed",
  }),
  changePassword: msg({
    id: "success.password.changed",
    message: "Password changed",
  }),
  revokePasswordTotp: msg({
    id: "success.password-totp.revoked",
    message: "Password and authenticator turned off",
  }),
  endSession: msg({ id: "success.session.ended", message: "Session ended" }),
  endOtherSessions: msg({
    id: "success.sessions.others_ended",
    message: "Other sessions ended",
  }),
  endAllSessions: msg({
    id: "success.sessions.ended",
    message: "Signed out everywhere",
  }),
  clearSignInLocks: msg({
    id: "success.sign-in-locks.cleared",
    message: "Sign-in unlocked",
  }),
  unlinkIdentity: msg({
    id: "success.identity.unlinked",
    message: "Identity unlinked",
  }),
  revokeToken: msg({
    id: "success.token.revoked",
    message: "Access token revoked",
  }),
  approveDevice: msg({
    id: "success.device.approved",
    message: "Pairing approved. Continue on the new device.",
  }),
  declineDevice: msg({
    id: "success.device.declined",
    message: "Pairing declined",
  }),
  cancelDevicePairing: msg({
    id: "success.device.approval-revoked",
    message: "Approval revoked",
  }),
  saveAccount: msg({ id: "success.account.saved", message: "Account saved" }),
  enableAccount: msg({
    id: "success.account.enabled",
    message: "Account enabled",
  }),
  disableAccount: msg({
    id: "success.account.disabled",
    message: "Account disabled",
  }),
  deleteAccount: msg({
    id: "success.account.deleted",
    message: "Account deleted",
  }),
  createGroup: msg({
    id: "success.group.created",
    message: "User group created",
  }),
  saveGroup: msg({ id: "success.group.saved", message: "User group saved" }),
  deleteGroup: msg({
    id: "success.group.deleted",
    message: "User group deleted",
  }),
  saveGroupDecision: msg({
    id: "success.group.decision-saved",
    message: "Decision saved",
  }),
  clearGroupDecision: msg({
    id: "success.group.decision-cleared",
    message: "Decision cleared",
  }),
  revokeInvitation: msg({
    id: "success.invitation.revoked",
    message: "Invitation revoked",
  }),
  saveInstanceName: msg({
    id: "success.instance-name.saved",
    message: "Instance name saved",
  }),
  maintenanceOn: msg({
    id: "success.maintenance.on",
    message: "Maintenance mode turned on",
  }),
  maintenanceSaved: msg({
    id: "success.maintenance.saved",
    message: "Maintenance settings saved",
  }),
  updateInstanceIcon: msg({
    id: "success.instance-icon.updated",
    message: "Icon updated",
  }),
  removeInstanceIcon: msg({
    id: "success.instance-icon.removed",
    message: "Icon removed",
  }),
  saveSignInPage: msg({
    id: "success.sign-in-page.saved",
    message: "Sign-in page saved",
  }),
  addSignInImage: msg({
    id: "success.sign-in-image.added",
    message: "Image added",
  }),
  removeSignInImage: msg({
    id: "success.sign-in-image.removed",
    message: "Image removed",
  }),
  removeUnsplashKey: msg({
    id: "success.unsplash-key.removed",
    message: "Access key removed",
  }),
  removePixabayKey: msg({
    id: "success.pixabay-key.removed",
    message: "API key removed",
  }),
  saveClientIp: msg({
    id: "success.client-ip.saved",
    message: "Client IP settings saved",
  }),
  generateSigningKey: msg({
    id: "success.signing-key.generated",
    message: "Signing key generated",
  }),
  activateSigningKey: msg({
    id: "success.signing-key.activated",
    message: "Signing key activated",
  }),
  retireSigningKey: msg({
    id: "success.signing-key.retired",
    message: "Signing key retirement started",
  }),
  createIdentityProvider: msg({
    id: "success.identity-provider.created",
    message: "Provider created",
  }),
  saveIdentityProvider: msg({
    id: "success.identity-provider.saved",
    message: "Provider saved",
  }),
  setIdentityProviderSecret: msg({
    id: "success.identity-provider.secret-set",
    message: "Secret saved",
  }),
  enableIdentityProvider: msg({
    id: "success.identity-provider.enabled",
    message: "Provider enabled",
  }),
  disableIdentityProvider: msg({
    id: "success.identity-provider.disabled",
    message: "Provider disabled",
  }),
  deleteIdentityProvider: msg({
    id: "success.identity-provider.deleted",
    message: "Provider deleted",
  }),
  updateEntityIcon: msg({
    id: "success.entity-icon.updated",
    message: "Icon updated",
  }),
  removeEntityIcon: msg({
    id: "success.entity-icon.removed",
    message: "Icon removed",
  }),
  createOidcApp: msg({
    id: "success.oidc-app.created",
    message: "Application created",
  }),
  saveOidcApp: msg({
    id: "success.oidc-app.saved",
    message: "Application saved",
  }),
  saveIdentityProjection: msg({
    id: "success.identity-projection.saved",
    message: "Identity projection saved",
  }),
  enableApp: msg({ id: "success.app.enabled", message: "Application enabled" }),
  disableApp: msg({
    id: "success.app.disabled",
    message: "Application disabled",
  }),
  deleteApp: msg({ id: "success.app.deleted", message: "Application deleted" }),
  reingestMetadata: msg({
    id: "success.saml-app.metadata-reingested",
    message: "Metadata re-imported",
  }),
  restrictAppAccess: msg({
    id: "success.app.access-restricted",
    message: "Access restricted to the selected user groups",
  }),
  openAppAccess: msg({
    id: "success.app.access-opened",
    message: "Access opened to all accounts",
  }),
  saveAppGroups: msg({
    id: "success.app.groups-saved",
    message: "User group selection saved",
  }),
  assignAppManager: msg({
    id: "success.app.manager-assigned",
    message: "Manager assigned",
  }),
  removeAppManager: msg({
    id: "success.app.manager-removed",
    message: "Manager removed",
  }),
  validateOperatorSession: msg({
    id: "success.operator-session.validated",
    message: "Operator session is still valid",
  }),
};
