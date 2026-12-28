import assert from "node:assert/strict";
import test from "node:test";
import { classifyConnectError } from "../src/connect-errors.js";

test("classifyConnectError maps Chromium cert and network errors to friendly categories", () => {
  assert.deepEqual(
    classifyConnectError(new Error("ERR_CERT_AUTHORITY_INVALID (-202) loading 'https://hub.example/?token=secret'"), false),
    { code: "cert_untrusted", technical: "ERR_CERT_AUTHORITY_INVALID" },
  );
  assert.deepEqual(
    classifyConnectError(new Error("ERR_CERT_AUTHORITY_INVALID (-202)"), true),
    { code: "cert_pin_mismatch", technical: "ERR_CERT_AUTHORITY_INVALID" },
  );
  assert.equal(classifyConnectError({ code: "ERR_CERT_DATE_INVALID", message: "expired" }).code, "cert_expired");
  assert.equal(classifyConnectError(new Error("ERR_SSL_PROTOCOL_ERROR")).code, "tls_protocol");
  assert.equal(classifyConnectError(new Error("ERR_CONNECTION_REFUSED")).code, "connection_refused");
  assert.equal(classifyConnectError(new Error("ERR_NAME_NOT_RESOLVED")).code, "dns_failed");
  assert.equal(classifyConnectError(new Error("ERR_CONNECTION_TIMED_OUT")).code, "timeout");
  assert.equal(classifyConnectError(new Error("ERR_INTERNET_DISCONNECTED")).code, "offline");
  assert.deepEqual(classifyConnectError(new Error("unexpected https://hub.example/#token=secret")), { code: "unknown" });
});

test("classifyConnectError maps Node TLS, DNS, cause-wrapped, and AggregateError probe failures without leaking URLs", () => {
  assert.deepEqual(
    classifyConnectError(Object.assign(new Error("certificate has expired"), { code: "CERT_HAS_EXPIRED" })),
    { code: "cert_expired", technical: "CERT_HAS_EXPIRED" },
  );
  assert.deepEqual(
    classifyConnectError(Object.assign(new Error("certificate is not yet valid"), { code: "CERT_NOT_YET_VALID" })),
    { code: "cert_expired", technical: "CERT_NOT_YET_VALID" },
  );
  for (const code of [
    "DEPTH_ZERO_SELF_SIGNED_CERT",
    "SELF_SIGNED_CERT_IN_CHAIN",
    "UNABLE_TO_VERIFY_LEAF_SIGNATURE",
    "UNABLE_TO_GET_ISSUER_CERT_LOCALLY",
    "ERR_TLS_CERT_ALTNAME_INVALID",
  ]) {
    assert.deepEqual(
      classifyConnectError(Object.assign(new Error("tls verify failed"), { code }), false),
      { code: "cert_untrusted", technical: code },
      code,
    );
    assert.deepEqual(
      classifyConnectError(Object.assign(new Error("tls verify failed"), { code }), true),
      { code: "cert_pin_mismatch", technical: code },
      `${code} pinned`,
    );
  }
  assert.deepEqual(
    classifyConnectError(Object.assign(new Error("wrong version number"), { code: "EPROTO" })),
    { code: "tls_protocol", technical: "EPROTO" },
  );
  assert.deepEqual(
    classifyConnectError(Object.assign(new Error("handshake failure"), { code: "ERR_TLS_HANDSHAKE_TIMEOUT" })),
    { code: "tls_protocol", technical: "ERR_TLS_HANDSHAKE_TIMEOUT" },
  );
  assert.deepEqual(
    classifyConnectError(Object.assign(new Error("getaddrinfo EAI_AGAIN hub.example"), { code: "EAI_AGAIN" })),
    { code: "dns_failed", technical: "EAI_AGAIN" },
  );

  // Cause-wrapped error (e.g. fetch/network wrapper) and Node AggregateError (dual-stack connect).
  const wrapped = new Error("fetch failed https://hub.example/?token=secret", {
    cause: Object.assign(new Error("connect ECONNREFUSED"), { code: "ECONNREFUSED" }),
  });
  assert.deepEqual(classifyConnectError(wrapped), { code: "connection_refused", technical: "ECONNREFUSED" });

  const agg = new AggregateError(
    [
      Object.assign(new Error("connect ECONNREFUSED [2001:db8::1]:18662"), { code: "ECONNREFUSED" }),
      Object.assign(new Error("connect ECONNREFUSED 192.0.2.10:18662"), { code: "ECONNREFUSED" }),
    ],
    "",
  );
  assert.deepEqual(classifyConnectError(agg), { code: "connection_refused", technical: "ECONNREFUSED" });

  // Cyclic cause chains must terminate cleanly without overflowing the stack.
  const cyclic: { message: string; cause?: unknown } = { message: "loop https://hub.example/?token=secret" };
  cyclic.cause = cyclic;
  assert.deepEqual(classifyConnectError(cyclic), { code: "unknown" });
});
