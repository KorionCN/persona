export type ConnectErrorCode =
  | "cert_untrusted"
  | "cert_pin_mismatch"
  | "cert_expired"
  | "tls_protocol"
  | "connection_refused"
  | "dns_failed"
  | "timeout"
  | "offline"
  | "invalid_url"
  | "unknown";

export interface ConnectErrorInfo {
  readonly code: ConnectErrorCode;
  readonly technical?: string;
}

const CHROMIUM_TOKEN = /\bERR_[A-Z0-9_]+\b/;
const MAX_ERROR_NODES = 16;

function collectErrors(root: unknown): readonly Record<string, unknown>[] {
  const visited = new Set<object>();
  const queue: unknown[] = [root];
  const collected: Record<string, unknown>[] = [];
  while (queue.length > 0 && collected.length < MAX_ERROR_NODES) {
    const current = queue.shift();
    if (!current || typeof current !== "object" || visited.has(current)) continue;
    visited.add(current);
    const rec = current as Record<string, unknown>;
    collected.push(rec);
    if (rec.cause && typeof rec.cause === "object") queue.push(rec.cause);
    if (Array.isArray(rec.errors)) {
      for (const child of rec.errors) {
        if (queue.length + collected.length >= MAX_ERROR_NODES * 2) break;
        if (child && typeof child === "object") queue.push(child);
      }
    }
  }
  return collected;
}

/** Extract a short sanitized Chromium/network code without leaking URLs, query parameters, or tokens. */
function extractTechnicalCode(errors: readonly Record<string, unknown>[]): string | undefined {
  for (const error of errors) {
    const rawCode = error.code;
    if (typeof rawCode === "string") {
      const match = rawCode.match(CHROMIUM_TOKEN);
      if (match) return match[0];
      if (/^[A-Z0-9_-]{2,48}$/.test(rawCode)) return rawCode;
    }
    const rawMessage = error.message;
    if (typeof rawMessage === "string") {
      const match = rawMessage.match(CHROMIUM_TOKEN);
      if (match) return match[0];
    }
  }
  return undefined;
}

/** Map raw Chromium / Electron / Node probe failures to plain-language error categories. */
export function classifyConnectError(error: unknown, hadPin = false): ConnectErrorInfo {
  const errors = collectErrors(error);
  const technical = extractTechnicalCode(errors);
  const parts: string[] = [];
  if (technical) parts.push(technical);
  for (const item of errors) {
    if (typeof item.code === "string") parts.push(item.code);
    if (typeof item.message === "string") parts.push(item.message);
  }
  const haystack = parts.join(" ");

  let code: ConnectErrorCode = "unknown";
  if (/ERR_CERT_DATE_INVALID|CERT_HAS_EXPIRED|CERT_NOT_YET_VALID/.test(haystack)) {
    code = "cert_expired";
  } else if (/ERR_CERT_(?:AUTHORITY_INVALID|COMMON_NAME_INVALID|INVALID|NO_REVOCATION_MECHANISM|UNABLE_TO_CHECK_REVOCATION|REVOKED)|DEPTH_ZERO_SELF_SIGNED_CERT|SELF_SIGNED_CERT_IN_CHAIN|UNABLE_TO_VERIFY_LEAF_SIGNATURE|UNABLE_TO_GET_ISSUER_CERT_LOCALLY|ERR_TLS_CERT_ALTNAME_INVALID/.test(haystack)) {
    code = hadPin ? "cert_pin_mismatch" : "cert_untrusted";
  } else if (/ERR_SSL_|ERR_TLS_|\bEPROTO\b/.test(haystack)) {
    code = "tls_protocol";
  } else if (/ERR_CONNECTION_REFUSED|ECONNREFUSED/.test(haystack)) {
    code = "connection_refused";
  } else if (/ERR_NAME_NOT_RESOLVED|ENOTFOUND|EAI_AGAIN|EAI_NONAME/.test(haystack)) {
    code = "dns_failed";
  } else if (/ERR_(?:CONNECTION_TIMED_OUT|TIMED_OUT)|ETIMEDOUT/.test(haystack)) {
    code = "timeout";
  } else if (/ERR_(?:INTERNET_DISCONNECTED|NETWORK_CHANGED|ADDRESS_UNREACHABLE)|ENETUNREACH|EHOSTUNREACH/.test(haystack)) {
    code = "offline";
  }

  return technical ? { code, technical } : { code };
}
