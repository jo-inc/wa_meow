/**
 * Session-backup key resolution for the bundled Go server.
 *
 * Earlier builds injected a fixed key whenever WHATSAPP_SESSION_KEY was unset.
 * That key is published in this repository, so any session database encrypted
 * with it can be decrypted by anyone who obtains the backup ciphertext. The
 * server must therefore start with a genuinely private key, an explicitly
 * requested throwaway key, or no key at all (encrypted backup then stays off).
 */

import { randomBytes } from "crypto";

/** The key older builds injected when no key was configured. Never usable. */
export const PUBLISHED_DEVELOPMENT_SESSION_KEY =
  "MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE=";

export interface SessionKeyResolution {
  /** Key to hand the server, or undefined to leave encrypted backup disabled. */
  key?: string;
  /** Operator-facing explanation when no private key was configured. */
  warning?: string;
}

function wantsEphemeralKey(value: string | undefined): boolean {
  const flag = (value ?? "").trim().toLowerCase();
  return flag === "1" || flag === "true" || flag === "yes";
}

export function resolveServerSessionKey(
  env: Record<string, string | undefined>,
  generateKey: () => string = () => randomBytes(32).toString("base64")
): SessionKeyResolution {
  const configured = (env.WHATSAPP_SESSION_KEY ?? "").trim();

  if (configured === PUBLISHED_DEVELOPMENT_SESSION_KEY) {
    return {
      warning:
        "WHATSAPP_SESSION_KEY is the published development key, so encrypted session backup stays disabled. Generate a private key with: openssl rand -base64 32",
    };
  }

  if (configured !== "") {
    return { key: configured };
  }

  if (wantsEphemeralKey(env.WHATSAPP_EPHEMERAL_SESSION_KEY)) {
    return {
      key: generateKey(),
      warning:
        "WHATSAPP_EPHEMERAL_SESSION_KEY is set: using a throwaway session key for this run only. Backups made now cannot be restored after a restart.",
    };
  }

  return {
    warning:
      "WHATSAPP_SESSION_KEY is not set, so encrypted session backup stays disabled. Set a private key in production, or set WHATSAPP_EPHEMERAL_SESSION_KEY=1 for a throwaway development key.",
  };
}
