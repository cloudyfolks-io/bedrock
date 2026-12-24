import type { MessageDescriptor } from "@lingui/core";

const catalog: Record<string, MessageDescriptor> = {
  invalid_credentials: { id: "login.error.invalid_credentials", message: "That username or password is not correct." },
  locked: { id: "login.error.locked", message: "This account is temporarily locked. Try again later." },
  rate_limited: { id: "login.error.rate_limited", message: "Too many attempts. Wait a moment and try again." },
  invalid_code: { id: "login.error.invalid_code", message: "That code is not correct." },
  provider_error: { id: "login.error.provider_error", message: "The identity provider could not complete sign-in." },
  grant_not_held: { id: "account.tokens.error.grant_not_held", message: "You do not have that role in that project." },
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

const factorCatalog: Record<string, MessageDescriptor> = {
  proof_required: { id: "account.factor.error.proof_required", message: "Enter your password to continue." },
  sign_in_again: {
    id: "account.factor.error.sign_in_again",
    message: "Your sign-in is older than 5 minutes. Sign out, sign in again and repeat this.",
  },
  invalid_credentials: { id: "account.factor.error.invalid_credentials", message: "That password is not correct." },
  factor_unavailable: {
    id: "account.factor.error.factor_unavailable",
    message: "This method is not available now. Try again later.",
  },
  email_required: {
    id: "account.factor.error.email_required",
    message: "This method needs an email address. Ask an administrator to add one to your account.",
  },
  email_taken: {
    id: "account.factor.error.email_taken",
    message: "Another user of this method has your email address. Ask an administrator.",
  },
  enrolment_lost: {
    id: "account.factor.error.enrolment_lost",
    message: "The setup expired or changed. Set up the method again.",
  },
  not_allowed: { id: "account.factor.error.not_allowed", message: "You cannot use this method." },
  second_factor_required: {
    id: "account.factor.error.second_factor_required",
    message: "You need a second factor, and no other one works now. You cannot remove this one.",
  },
};

export function factorErrorDescriptor(code: string): MessageDescriptor {
  return factorCatalog[code] ?? errorDescriptor(code);
}

export function errorDescriptor(code: string): MessageDescriptor {
  return catalog[code] ?? { id: "login.error.unknown", message: "Something went wrong. Try again." };
}
