import type { QueryClient } from "@tanstack/react-query";
import {
  configureSudo,
  type SudoRequest,
  sudoMethodsQueryOptions,
} from "@/api/sudo";

/**
 * Mounts the sudo runner for a component rendered without the console layout,
 * with the window open or closed. An open window lets a guarded write through
 * without the prompt; a closed one records each prompt in the returned list
 * instead of drawing the dialog. The methods read is seeded, so neither sends
 * a request of its own. Pair with `resetSudo` in `afterEach`.
 */
export function mountSudo(
  queryClient: QueryClient,
  { fresh }: { fresh: boolean },
): SudoRequest[] {
  const prompts: SudoRequest[] = [];
  queryClient.setQueryData(sudoMethodsQueryOptions().queryKey, {
    methods: ["password_totp"],
    fresh,
  });
  configureSudo({
    queryClient,
    set: (request) => {
      if (request) prompts.push(request);
    },
    setFresh: () => undefined,
    getFresh: () => fresh,
  });
  return prompts;
}
