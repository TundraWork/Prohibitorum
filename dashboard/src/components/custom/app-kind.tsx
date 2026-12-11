import { useLingui } from "@lingui/react/macro";
import { Blocks, FileKey, type LucideIcon, Route } from "lucide-react";
import { Badge } from "@/components/ui/badge";
import { cn } from "@/lib/utils";

export type AppKind = "oidc" | "saml" | "forward_auth";

/**
 * The console's glyph, name and plain-language hint for each kind of
 * application, so every screen that shows a kind speaks one vocabulary.
 */
export function useAppKind(kind: AppKind): {
  Icon: LucideIcon;
  name: string;
  hint: string;
} {
  const { t } = useLingui();
  return {
    oidc: {
      Icon: Blocks,
      name: "OIDC",
      hint: t({
        id: "launcher.kind.oidc",
        message: "OpenID Connect sign-in",
      }),
    },
    saml: {
      Icon: FileKey,
      name: "SAML",
      hint: t({ id: "launcher.kind.saml", message: "SAML sign-in" }),
    },
    forward_auth: {
      Icon: Route,
      name: t({
        id: "launcher.kind.forward_auth.name",
        message: "Forward auth",
      }),
      hint: t({
        id: "launcher.kind.forward_auth",
        message: "Requires sign-in to access",
      }),
    },
  }[kind];
}

/**
 * A kind of application as a static capsule: glyph and name, no tooltip and
 * nothing to focus, so it can sit inside a label. The kind is told by glyph
 * and words, never by colour.
 */
export function AppKindBadge({
  kind,
  className,
}: {
  kind: AppKind;
  className?: string;
}) {
  const { Icon, name } = useAppKind(kind);
  return (
    <Badge
      variant="outline"
      className={cn("rounded-full text-muted-foreground", className)}
    >
      <Icon aria-hidden="true" />
      {name}
    </Badge>
  );
}
