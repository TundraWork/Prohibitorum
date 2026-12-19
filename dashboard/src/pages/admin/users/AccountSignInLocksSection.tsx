import { Trans, useLingui } from "@lingui/react/macro";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { LockKeyhole } from "lucide-react";
import type { components } from "@/api/generated/schema";
import { clearAccountSignInLocksMutationOptions } from "@/api/mutations";
import { accountSignInLocksQueryOptions } from "@/api/queries";
import { quietQuery, withInlineReport } from "@/app/query-client";
import { Button } from "@/components/custom/Button";
import { useInlineFailure } from "@/components/custom/InlineFailure";
import { ItemListEmpty, ItemListRow } from "@/components/custom/ItemList";
import { AccessSection } from "@/pages/admin/users/AccessSection";

type SignInLock = components["schemas"]["SignInLock"];

/**
 * The account's sign-in methods that repeated failed attempts locked, each
 * until a time, and the one action that lifts them all.
 *
 * A lock is kept per browser: browsers the account has signed in on before
 * count their own failures, and every other browser shares one count. So the
 * row says which of the two a lock is on, since a lock on the shared count is
 * what someone else's guessing leaves behind. Unlocking resets every count of
 * the account and asks for a fresh identity check, as it lets guessing start
 * again.
 */
export function AccountSignInLocksSection({
  accountId,
}: {
  accountId: number;
}) {
  const { t, i18n } = useLingui();
  const queryClient = useQueryClient();
  const locks = useQuery(quietQuery(accountSignInLocksQueryOptions(accountId)));
  const clear = useMutation(
    withInlineReport(clearAccountSignInLocksMutationOptions(queryClient), true),
  );
  const failure = useInlineFailure();
  const rows = locks.data?.items ?? [];
  const time = new Intl.DateTimeFormat(i18n.locale, { timeStyle: "short" });

  const method = (lock: SignInLock) => {
    switch (lock.factor) {
      case "password":
        return t({
          id: "admin.user.sign-in-locks.password",
          message: "Password",
        });
      case "totp":
        return t({
          id: "admin.user.sign-in-locks.totp",
          message: "Authenticator code",
        });
      default:
        return t({
          id: "admin.user.sign-in-locks.recovery-code",
          message: "Recovery code",
        });
    }
  };

  return (
    <AccessSection
      id="sign-in-locks"
      icon={<LockKeyhole />}
      title={<Trans id="admin.user.sign-in-locks.title">Sign-in locks</Trans>}
      description={
        <Trans id="admin.user.sign-in-locks.description">
          Sign-in methods that have been locked after repeated failed attempts.
          Each lock is lifted automatically at the time shown.
        </Trans>
      }
      label={t({
        id: "admin.user.sign-in-locks.table",
        message: "Sign-in locks",
      })}
      query={locks}
      writeError={failure.error}
      empty={
        <ItemListEmpty>
          <Trans id="admin.user.sign-in-locks.empty">
            No sign-in methods are currently locked
          </Trans>
        </ItemListEmpty>
      }
      footer={
        rows.length > 0 ? (
          <Button
            variant="outline"
            pending={clear.isPending}
            onClick={() => {
              failure.clear();
              clear.mutate(accountId, { onError: failure.report });
            }}
          >
            <Trans id="admin.user.sign-in-locks.clear">Unlock sign-in</Trans>
          </Button>
        ) : undefined
      }
    >
      {rows.map((lock) => {
        const until = time.format(new Date(lock.lockedUntil));
        const attempts = lock.failedAttempts;
        return (
          <ItemListRow
            key={`${lock.factor}-${lock.knownBrowser}-${lock.lockedUntil}`}
            icon={<LockKeyhole aria-hidden="true" />}
            title={method(lock)}
            details={[
              <Trans key="until" id="admin.user.sign-in-locks.until">
                Locked until {until}
              </Trans>,
              <Trans key="attempts" id="admin.user.sign-in-locks.attempts">
                Failed attempts: {attempts}
              </Trans>,
              lock.knownBrowser ? (
                <Trans key="scope" id="admin.user.sign-in-locks.known-browser">
                  Applies to: a browser previously used to sign in to this
                  account
                </Trans>
              ) : (
                <Trans key="scope" id="admin.user.sign-in-locks.other-browsers">
                  Applies to: browsers not previously used to sign in to this
                  account
                </Trans>
              ),
            ]}
          />
        );
      })}
    </AccessSection>
  );
}
