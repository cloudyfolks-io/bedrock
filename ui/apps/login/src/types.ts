export type ChallengeType =
  | "username"
  | "saxess"
  | "factor"
  | "password"
  | "totp"
  | "recovery"
  | "totp-enroll"
  | "providers"
  | "redirect"
  | "device-confirm"
  | "done"
  | "error";

export interface ProviderChoice {
  name: string;
  displayName: string;
  type: "ldap" | "oidc";
}

export interface FactorChoice {
  name: string;
  displayName: string;
}

export interface FactorChallenge extends FactorChoice {
  code: string;
  expiresAt: string;
}

export interface TOTPEnrollment {
  otpauthURL: string;
  secret: string;
}

export interface DeviceChallenge {
  userCode: string;
  clientID: string;
  scopes: string[];
}

export interface ChallengeError {
  code: string;
}

export interface Challenge {
  type: ChallengeType;
  csrf?: string;
  username?: string;
  saxess?: boolean;
  signInMethods?: FactorChoice[];
  factor?: FactorChallenge;
  factors?: FactorChoice[];
  methods?: string[];
  providers?: ProviderChoice[];
  redirect?: string;
  enroll?: TOTPEnrollment;
  recoveryCodes?: string[];
  device?: DeviceChallenge;
  error?: ChallengeError;
}

export interface Answer {
  type: string;
  username?: string;
  password?: string;
  code?: string;
  provider?: string;
  approve?: boolean;
  method?: string;
}

export interface AccountMethod {
  method: string;
  enrolledAt: string | null;
  lastUsed: string | null;
}

export interface AccountFactor {
  name: string;
  displayName: string;
  enrolled: boolean;
  pending: boolean;
}

export type ProofKind = "totp" | "password" | "session";

export interface Proof {
  password?: string;
  code?: string;
}

export interface AddedFactor {
  display: { text?: string; values?: { label: string; value: string }[]; qr?: string };
  expiresAt: string;
}

export interface Account {
  user: {
    name: string;
    username: string;
    displayName: string;
    email: string;
    source: string;
    groups: string[];
  };
  methods: AccountMethod[];
  factors: AccountFactor[];
  proof: ProofKind;
  csrf: string;
}

export interface TokenGrant {
  project: string;
  role: string;
}

export interface ProjectChoice {
  name: string;
  displayName: string;
  roles: string[];
}

export interface TokenInfo {
  id: string;
  description: string;
  grants: TokenGrant[];
  expiresAt: string | null;
  lastUsed: string | null;
}

export interface SessionInfo {
  id: string;
  current: boolean;
  authTime: string;
  lastSeen: string | null;
  userAgent: string;
  clientIP: string;
}
