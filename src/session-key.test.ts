import { describe, it, expect } from "vitest";
import {
  PUBLISHED_DEVELOPMENT_SESSION_KEY,
  resolveServerSessionKey,
} from "./session-key.js";

describe("resolveServerSessionKey", () => {
  it("passes a configured private key through", () => {
    const resolved = resolveServerSessionKey({ WHATSAPP_SESSION_KEY: "cHJpdmF0ZQ==" });

    expect(resolved.key).toBe("cHJpdmF0ZQ==");
    expect(resolved.warning).toBeUndefined();
  });

  it("supplies no key when none is configured", () => {
    const resolved = resolveServerSessionKey({});

    expect(resolved.key).toBeUndefined();
    expect(resolved.warning).toContain("WHATSAPP_SESSION_KEY is not set");
  });

  it("refuses the published development key", () => {
    const resolved = resolveServerSessionKey({
      WHATSAPP_SESSION_KEY: PUBLISHED_DEVELOPMENT_SESSION_KEY,
    });

    expect(resolved.key).toBeUndefined();
    expect(resolved.warning).toContain("published development key");
  });

  it("never falls back to the published development key", () => {
    for (const env of [{}, { WHATSAPP_SESSION_KEY: "" }, { WHATSAPP_EPHEMERAL_SESSION_KEY: "1" }]) {
      expect(resolveServerSessionKey(env).key).not.toBe(PUBLISHED_DEVELOPMENT_SESSION_KEY);
    }
  });

  it("generates a throwaway key only when development opts in", () => {
    const resolved = resolveServerSessionKey(
      { WHATSAPP_EPHEMERAL_SESSION_KEY: "1" },
      () => "dGhyb3dhd2F5"
    );

    expect(resolved.key).toBe("dGhyb3dhd2F5");
    expect(resolved.warning).toContain("throwaway");
  });

  it("generates a distinct 32-byte key per run", () => {
    const first = resolveServerSessionKey({ WHATSAPP_EPHEMERAL_SESSION_KEY: "true" }).key!;
    const second = resolveServerSessionKey({ WHATSAPP_EPHEMERAL_SESSION_KEY: "true" }).key!;

    expect(Buffer.from(first, "base64")).toHaveLength(32);
    expect(first).not.toBe(second);
  });
});
