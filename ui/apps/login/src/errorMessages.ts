import type { MessageDescriptor } from "@lingui/core";

const catalog: Record<string, MessageDescriptor> = {
  invalid_credentials: { id: "login.error.invalid_credentials", message: "That username or password is not correct." },
  locked: { id: "login.error.locked", message: "This account is temporarily locked. Try again later." },
  rate_limited: { id: "login.error.rate_limited", message: "Too many attempts. Wait a moment and try again." },
  invalid_code: { id: "login.error.invalid_code", message: "That code is not correct." },
  provider_error: { id: "login.error.provider_error", message: "The identity provider could not complete sign-in." },
  disabled: { id: "login.error.disabled", message: "This account is disabled." },
  denied: { id: "login.error.denied", message: "The sign-in was denied. Start it again from the application." },
  expired: { id: "login.error.expired", message: "The sign-in expired. Start it again from the application." },
  method_revoked: {
    id: "login.error.method_revoked",
    message: "This sign-in method can no longer be used for this sign-in. Start it again from the application.",
  },
  factor_unavailable: {
    id: "login.error.factor_unavailable",
    message: "This sign-in method is not available now. Use another way to sign in or try again later.",
  },
};

const passwordCatalog: Record<string, MessageDescriptor> = {
  password_too_short: { id: "account.password.error.password_too_short", message: "The password needs at least 12 characters." },
  password_has_username: { id: "account.password.error.password_has_username", message: "The password must not contain the user name." },
  password_has_email: {
    id: "account.password.error.password_has_email",
    message: "The password must not contain the part of the email address before the @.",
  },
};

export function passwordErrorDescriptor(code: string): MessageDescriptor | undefined {
  return passwordCatalog[code];
}

export function errorDescriptor(code: string): MessageDescriptor {
  return catalog[code] ?? { id: "login.error.unknown", message: "Something went wrong. Try again." };
}
