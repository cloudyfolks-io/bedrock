# Identity and access

`bedrock-authn` gives every user one identity for the whole cluster.
Sign in once at `https://sso.<platform.host>/login/`. Use the token
from sign-in with `kubectl`. Other Dadehat services also accept this
token.

## Platform domain

Every cluster needs a platform domain. Set it in `cluster.yaml` before
`bedrock init`:

```yaml
apiVersion: platform.cloudyfolks.io/v1alpha1
kind: ClusterConfig
metadata:
  name: lab
spec:
  platform:
    host: cloud.example.com
```

The domain is required. Bedrock does not choose a domain for you. The
domain must follow these rules:

- It uses only lowercase letters, digits and hyphens, with dots between
  the labels.
- It has at least two labels.
- Each label has 1 to 63 characters. A label does not start or end with
  a hyphen.
- It has at most 253 characters.
- It is not an IP address.

The domain does not need to be registered. For example,
`e2e.bedrock.test` is valid.

Point the domain and its `sso.`, `api.`, `console.` and `upload.` names
at the cluster VIP. Set name resolution on clients and on each control-plane
host before installation. Use DNS for clients. If the controllers depend on
this cluster for DNS, add the issuer to their `/etc/hosts` before installation.

Each kube-apiserver uses its host resolver to reach the issuer at
`https://sso.<platform.host>`. It must trust the certificate for that name.
It reads `/.well-known/openid-configuration` and gets the public signing
keys from the `jwks_uri` in that document. If sign-in succeeds but an API
request returns HTTP `401`, check the kube-apiserver logs. Check that the
affected controller can resolve the issuer and reach both URLs with the CA
used by its authentication configuration.

kube-apiserver accepts only access tokens with the audience `bedrock`.
Only the first-party clients `bedrock-cli` and `bedrock-console` and the
[service accounts](#service-accounts) get that audience. Any other `OAuthClient` gets access tokens for its own
client ID only, so a sign-in to a third-party service never hands that
service a Kubernetes credential.

After startup, kube-apiserver tries discovery in the background. The authn
service can accept sign-ins before kube-apiserver can verify the access
tokens. A failed discovery is retried.

## Users and groups

A `User` object holds a username, a display name and an email. It also
lists the sign-in methods the user may use. It also lists the Bedrock
groups the user belongs to. A username is a DNS-1123 subdomain, such as
`alice`, or an email address.

`bedrock init` creates the first user, named `admin`. `bedrock init`
puts `admin` in the group `bedrock-admins`. A `ClusterRoleBinding` maps
the group `bedrock-admins` to the role `cluster-admin`.

A `Group` object can add members beyond a `User`'s own `spec.groups`
field. A `Group` carries a description. A `Group` can require a second
sign-in factor for every member: set `spec.requireSecondFactor: true`
on the `Group`.

Kubernetes sees every Bedrock group with the prefix `bedrock:`. For
example, Kubernetes sees the group `ops` as `bedrock:ops`. Name a
`RoleBinding` or `ClusterRoleBinding` subject the same way:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: ops-edit
  namespace: team-a
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: edit
subjects:
  - kind: Group
    name: bedrock:ops
    apiGroup: rbac.authorization.k8s.io
```

## Local passwords, TOTP and recovery codes

`bedrock-authn` checks a local user's password with argon2id. The
Setting `authn.lockout-threshold` sets how many wrong attempts lock the
account. The default is 5 wrong attempts inside fifteen minutes. After
that many wrong attempts, the account locks for fifteen minutes. Each
further lock doubles the lock time, up to four hours.

During a lockout, sign-in still answers `invalid_credentials`. This is
the same answer a wrong password gets. The answer never says the
account is locked. An administrator sees the lock in the `User`'s own
status field, `status.lockedUntil`. Clear a lock with
`bedrock authn reset-password`.

`bedrock-authn` also rate-limits credential checks. Each replica allows
10 attempts per minute for each pair of client address and username.
Each replica also runs at most 4 credential checks at once. This limit
covers two login requests: the login step answer, and the login
challenge request. This limit also covers three account requests: an
account password change, an account TOTP check and account
recovery-code generation. It also covers two steps of the account page
with [outside methods](#add-and-remove-an-outside-method): a check of a
local password as proof, and the recovery codes of a confirmation. No
call to an add-on counts against it. A sign-in allows at most 5 wrong TOTP or
recovery codes. After the fifth wrong code, start the sign-in again.

Each replica allows 600 sign-in starts per minute for each client
address, as Traefik sees it. A sign-in start is a request to `/oauth/v2/authorize` or to
`/oauth/v2/device_authorization`. When an LDAP provider is on, each
replica allows 30 username steps per minute for each client address.
Each replica keeps at most 5000 open sign-ins and 1000 open device
sign-ins. Past that number, a new sign-in gets the answer
`temporarily_unavailable`. Past any other limit, the answer is
`rate_limited` with HTTP status 429. This answer never names the
account or the check that was slow.

TOTP follows RFC 6238. A TOTP code has six digits and changes every
thirty seconds. `bedrock-authn` accepts one step of clock skew, earlier
or later. `bedrock-authn` accepts each code only once.

Enrollment shows a QR code and a base32 secret. Enrollment then asks
for one valid code. Only a valid code finishes the enrollment. A QR
code shown but never confirmed enrolls nothing.

A finished enrollment then shows ten recovery codes, once. A recovery
code is a second-factor answer, not an enrollment step. Use a recovery
code in place of a TOTP code or of an [outside second
factor](#an-outside-method-as-second-factor) at sign-in. A recovery code
cannot enroll or re-enroll TOTP. Each recovery code works once. Enrolling
TOTP again replaces all old recovery codes.

A second factor stays required after TOTP is gone when the policy asks
for one, or when the user has an outside second factor. The account page
then removes TOTP only if an outside second factor can confirm at that
moment. The recovery codes stay when the user has an outside second
factor. Otherwise they go with TOTP. The account page makes new recovery
codes for a user with TOTP or with an outside second factor.

Two more Settings control session and token lifetime. `authn.session-ttl`
sets the login session cookie lifetime. The default is `12h`.
`authn.refresh-ttl` sets the refresh token lifetime. The default is
`720h`.

An access token lives 10 minutes. `kubectl bedrock login` and the panel renew
it with the refresh token. Each renewal checks that the user exists and
is not disabled, and reads the groups again from the `User` and `Group`
objects. For an LDAP or OIDC user it also checks that the provider still
confirms the account, see [LDAP and OIDC users after
sign-in](#ldap-and-oidc-users-after-sign-in). To end a user's access at
once, set `spec.disabled` on the `User`.

A new password has these rules. They hold for the account page,
`bedrock authn create-admin`, `bedrock authn reset-password` and
`bedrock init`.

- It has at least 12 characters. A character can take more than one byte.
- It does not contain the username, in any case of the letters. For a
  username that is an email address, it also does not contain the part
  before the `@`.
- It does not contain the part of the user's email address before the `@`.

There are no rules about kinds of characters. argon2id reads the whole
password, so there is no upper limit of its own. A request to
`bedrock-authn` holds 64 KiB at most, and a larger one is refused. The
rules apply when a password is set. An older password goes on working.

## Second-factor policy

Bedrock requires a second sign-in factor in three cases. The Setting
`authn.require-second-factor` is `true`. Or the user is in a `Group`
with `spec.requireSecondFactor: true`. Or the `OAuthClient` used to
sign in has `spec.requireSecondFactor: true`.

A user with TOTP, or with an [outside second
factor](#an-outside-method-as-second-factor), is asked for it at every
sign-in, also without one of these cases.

A user may need a second factor but have neither. In this case, sign-in
shows the TOTP enrollment screen at once. The user does not get a separate
step later.

An upstream OIDC provider can also satisfy this requirement: Bedrock
accepts an upstream `amr` claim of `mfa`, `otp` or `hwk`. A user who
signs in through LDAP always uses Bedrock TOTP instead, because LDAP
itself carries no `amr` claim.

## IdentityProviders

### LDAP

```yaml
apiVersion: iam.cloudyfolks.io/v1alpha1
kind: IdentityProvider
metadata:
  name: corp-ldap
  namespace: bedrock-system
spec:
  type: ldap
  displayName: Corp LDAP
  secretRef: corp-ldap-bind
  ldap:
    url: ldaps://ldap.example.com:636
    bindDN: cn=reader,dc=example,dc=com
    userSearch:
      baseDN: ou=people,dc=example,dc=com
      usernameAttribute: uid
    groupSearch:
      baseDN: ou=groups,dc=example,dc=com
      memberAttribute: member
      nameAttribute: cn
  groupMapping:
    - external: platform-ops
      group: ops
```

`bedrock-authn` reads the bind password from the key `bindPassword` in
the `Secret` named by `secretRef`. `bedrock-authn` binds with the
service account first. It then searches for the user with an escaped
filter. It then binds again as the user, with the password from
sign-in. A search that finds no entry, or more than one, fails the
same way as a wrong password.

Groups come from `groupSearch`. `bedrock-authn` binds as the service
account again before it searches for groups, so the user does not need
read access to the group entries. When `memberOfAttribute` is set
instead, groups come from that attribute on the user's own entry.
`groupMapping` turns an external group name into a Bedrock group. An
LDAP group missing from `groupMapping` grants no Bedrock membership.

`userSearch.filter` must leave out disabled accounts. Else a disabled
account keeps its access. The default filter is `(objectClass=person)`,
which does not do this. For Active Directory, use:

```yaml
    userSearch:
      baseDN: ou=people,dc=example,dc=com
      usernameAttribute: sAMAccountName
      filter: "(&(objectClass=user)(!(userAccountControl:1.2.840.113556.1.4.803:=2)))"
```

Read `docs/runbooks/ldap-check.md` before you wire in the platform
LDAP.

### OIDC

```yaml
apiVersion: iam.cloudyfolks.io/v1alpha1
kind: IdentityProvider
metadata:
  name: corp-oidc
  namespace: bedrock-system
spec:
  type: oidc
  displayName: Corp SSO
  secretRef: corp-oidc-client
  oidc:
    issuer: https://sso.example.com
    clientID: bedrock
  groupMapping:
    - external: platform-ops
      group: ops
```

`bedrock-authn` reads the client secret from the key `clientSecret` in
the `Secret`. Register this redirect URI with the upstream provider:
`https://sso.<platform.host>/api/v1/login/providers/<name>/callback`.

Bedrock checks that the provider is enabled before redirect and again
when it receives the callback. If the provider changes during the token
exchange, start the sign-in again with the current provider settings.

Without `oidc.scopes`, Bedrock asks for `openid`, `profile`, `email` and
`groups`, and for `offline_access` when the discovery document of the
provider lists it. With `oidc.scopes`, Bedrock asks for exactly those
scopes. Add `offline_access` to them. It brings the refresh token that
Bedrock needs to see later that the account is still there.

Bedrock keeps the upstream `sub` claim in `User.status.upstreamSubject`.
Bedrock takes the username from a configured claim. The default is
`preferred_username`. Upstream groups reach Bedrock the same way LDAP
groups do: only `groupMapping` can turn an upstream group into a
Bedrock group. An upstream group missing from `groupMapping` grants no
Bedrock membership, for LDAP and for OIDC alike.

## LDAP and OIDC users after sign-in

A provider can remove or disable an account at any time. Every ten
minutes, `bedrock-authn` asks the provider about each LDAP and OIDC user
that has a session, a refresh token or an API token. It asks the providers
at the same time, and each provider about one user at a time. A check of
many users takes longer, and the next check of that provider starts after
it ends. `maxUnverified` of a provider must be well above the time of one
check of it, else its users are refused between two checks. Bedrock logs a
warning when a check takes longer than `maxUnverified`.

- For LDAP it searches the user with `userSearch`. It updates the groups
  of the user.
- For OIDC it uses the refresh token of the provider. It keeps the token
  in the `Secret` `<user>-upstream` and stores each new one. When the new
  ID token names groups, it updates the groups of the user. When a
  `Secret` of that name holds something else, it stays as it is, and a
  sign-in that brings a refresh token fails.

A provider can spend a refresh token when it answers, so the new one must
not be lost. Bedrock writes the `Secret` once before each check of an OIDC
provider. When that fails, it uses no token. When a new token cannot be
stored within a minute, the check of that provider ends.

The check writes the groups of the provider into `User.spec.groups`. Add
a member of your own with a `Group` object.

The condition `UpstreamActive` of the `User` says what the provider said.

| Reason | Status | Meaning |
| --- | --- | --- |
| `Verified` | True | The provider has the account. |
| `NotFoundAtProvider` | False | No LDAP entry matches the user filter. |
| `GrantRevoked` | False | The OIDC provider answers `invalid_grant` for the refresh token. |
| `ProviderDisabled` | False | The `IdentityProvider` is disabled or gone. |

With the status False, Bedrock deletes the sessions and refresh tokens of
the user and refuses the user. API tokens stay, but they are refused. They
work again when the provider confirms the account again. A sign-in also
confirms it. A disabled or deleted `IdentityProvider` refuses its users at
once, before the next check.

A network or server error changes nothing. When a provider does not answer
five times in a row, its other users wait for the next check.
`spec.maxUnverified` of the `IdentityProvider` limits how long a user keeps
access while the provider does not confirm the account. The default is
`24h`. The smallest value is `30m`, and `0s` sets no limit. After the
limit, Bedrock refuses the user until the next good check or sign-in. A
user that no check and no sign-in has confirmed yet is refused too.

A renewal of a panel or `kubectl` login fails while the user is refused.
The panel then ends its session, and `kubectl` asks for a new sign-in. A
later good check does not bring such a login back. API tokens work again
after it.

`User.status.upstreamVerifiedAt` shows the last confirmation. It can be
behind by a twenty-fourth of the limit, one hour at most. The limit allows
for this.

Some OIDC providers give no refresh token, or answer a dead one with
another error than `invalid_grant`. Dex answers `invalid_request`. For
users of such a provider, the limit is what ends the access. Without a
refresh token, they sign in again within each limit, and their API tokens
work only for that long.

A wrong `userSearch.filter`, a wrong `baseDN` that exists, or a bind
account that may not read the users cuts every LDAP user at the next
check. Sign in as `admin`, which is a local user, and correct the
`IdentityProvider`.

## Sign-in with an outside method

An add-on can confirm a sign-in outside Bedrock, such as with a phone. A
`FactorProvider` in `bedrock-system` connects it:

```yaml
apiVersion: iam.cloudyfolks.io/v1alpha1
kind: FactorProvider
metadata:
  name: saxess
  namespace: bedrock-system
spec:
  displayName: sAxess Pro
  service:
    namespace: saxess
    name: saxess
    port: 8443
  uses: [sign-in]
  groups: [bedrock-admins]
```

This connects the [sAxess add-on](addons.md#saxess). With `uses: [sign-in]`,
the members of the groups sign in with the phone instead of a password. Add
`second-factor` to `uses` to also offer it after a password.

**Warning: with the use `sign-in`, whoever controls the add-on can sign
in as every enrolled user of these groups, without a password.** This
includes whoever can run commands in its pod, use its ServiceAccount or
change its data. For `bedrock-admins`, treat control of the add-on as
control of the cluster.

The sign-in page then has a button with the `displayName`. A user enters
the username and presses the button. The page shows a code of four digits,
the match code. The device shows a code too. The user approves only when
both codes are the same, returns to the page and selects Check approval.
The wait ends after two minutes at most. While it waits, the user can
select Use another way to sign in and return to the username. A second
factor is asked afterwards as after any sign-in, as the
[policy](#second-factor-policy) says. The method of the sign-in is not its
own second factor.

A user can sign in with the method when all of these are true:

- The `FactorProvider` exists and has the use `sign-in`.
- The user is in one of its `groups` and is not disabled.
- A `Credential` with the name `<user>-<provider>` has this `spec.userRef`
  and `spec.method`, has `status.enrolledAt` and has an owner reference to
  the `User` with the UID of the user.

The page shows the same wait to every other name, because Bedrock calls
the add-on only for a name that can use the method. When the add-on is
busy with earlier requests of a user, the user gets this wait too, and no
new request on the device. This hides who can use the method only while the
add-on works. When it is down, such a name gets "not available" and every
other name gets the wait. The call to the add-on also takes some time,
which a careful observer can measure.

Bedrock checks these conditions when the wait starts, when the add-on
approves, at the authorize callback and at the code exchange.

Sign-in with the method is only for the console at
`console.<platform.host>`. The device flow, `kubectl bedrock login` and
other OAuth clients do not offer it. Each replica allows 10 sign-in starts
per ten minutes for one username, from any address. For one username from
one address, it also allows 10 starts and 10 checks per minute.

The add-on serves the factor API under `/v1` over mutual TLS, at
`<name>.<namespace>.svc` with the port of `spec.service`. Its certificate
comes from the `ClusterIssuer` `bedrock-ca` and has that name. It must
require the client certificate of `bedrock-authn`, which has the DNS name
`factor-client.bedrock-authn.bedrock-system.svc`. It must keep a
challenge until the `expiresAt` of the request. When it drops one earlier,
the sign-in ends as expired, and that also tells that the name can use the
method.

When the add-on does not answer, the page says that the method is not
available. Password, LDAP, OIDC and TOTP sign-in never call an add-on.

To stop every use of an add-on, delete its `FactorProvider`. Sessions and
tokens that a sign-in already made stay. To remove the method from one user,
run `kubectl -n bedrock-system delete credential <user>-<provider>`.

Bedrock ships one add-on, [`saxess`](addons.md#saxess). It is off by default.

### Add and remove an outside method

A user adds an outside method on the account page, `/login/account`. The
page lists each `FactorProvider` whose groups allow the user.

1. The user selects Set up and gives the [proof](#proof). Bedrock creates
   the `Credential` `<user>-<provider>`, with an owner reference to the
   `User`, and asks the add-on to start a device. The page shows what the
   add-on answers, as text, values and a QR code, under "Message from"
   and the `displayName`.
2. The user sets up the device as the add-on says.
3. The user selects Confirm. When the add-on has a device that can
   approve, Bedrock sets `status.enrolledAt`. When the method is a second
   factor, a user without recovery codes gets ten, shown once.

Until the confirmation, the `Credential` is pending. A pending
`Credential` signs nobody in and asks for no second factor. The add-on
cannot confirm it.

`spec.secondFactor` is `true` when the provider has the use
`second-factor` at the moment the `Credential` is created. It does not
change later. To change it for a user, remove the method and add it
again. When the user confirms such a method, Bedrock drops a TOTP setup
that is not finished.

Add a device adds one more device to the same `Credential`.

Remove needs the proof too. Bedrock deletes the `Credential` first and
then tells the add-on to forget it, so it also works while the add-on is
down. Adding the method again creates a new `Credential`. Sessions and
tokens that a sign-in already made stay.

Bedrock removes one second factor of a user at a time. A removal that
starts while another one runs gets the answer `conflict`.

A user cannot remove a second factor when no other one is left to
confirm with and either the [policy](#second-factor-policy) asks for a
second factor or another outside second factor is enrolled. An
administrator can: `kubectl -n bedrock-system delete credential
<user>-<provider>`. A user who removes a confirmed method on the account
page, and then has neither TOTP nor an outside second factor, loses the
recovery codes too.

### Proof

A session alone changes no outside method. The account page asks for:

- a TOTP code, when the user set up TOTP before this sign-in,
- else the password, for a local or LDAP user,
- else, for an OIDC user, a sign-in that is at most 5 minutes old.

TOTP that was set up after the sign-in does not count, because a session
alone can set it up.

Setting up TOTP asks for the same proof when the user already has an
outside second factor.

### An outside method as second factor

A `Credential` with `spec.secondFactor: true` and `status.enrolledAt` makes
its method a second factor of the user. From then on, every sign-in of the
user asks for a second factor, in every flow: also the device flow,
`kubectl bedrock login` and other OAuth clients. There are two exceptions.
An upstream OIDC sign-in with a second factor of its own is enough. A
sign-in with this method as the first one does not ask for it again.

The user can confirm with the method when all of these are true:

- The `FactorProvider` exists and has the use `second-factor`.
- The user is in one of its `groups`, when it names any, and is not
  disabled.
- The `Credential` has `spec.secondFactor: true`, `status.enrolledAt` and
  an owner reference to the `User` with the UID of the user.

A user with TOTP starts on the TOTP screen, which has a button for each
such method. A user without TOTP gets these buttons alone. The sign-in page
then shows the match code and waits as for a sign-in. The user can switch
between the methods, TOTP and a recovery code.

**Deleting the `FactorProvider`, removing the use `second-factor` or
narrowing its `groups` never drops a user to the password alone.** The
`Credential` alone decides that a second factor is needed. Such a user signs
in with TOTP or a recovery code, or not at all. Sign-in never offers these
users to enroll TOTP with the password alone. To let such a user in again,
run `kubectl -n bedrock-system delete credential <user>-<provider>`.

When the add-on does not answer, the page says that the method is not
available, and TOTP and recovery codes still work. Each replica allows 10
starts and 10 checks per minute for one username from one address. These
limits are apart from those of sign-in with the method.

## Experimental sAxess Pro sign-in

sAxess Pro can approve browser sign-in for existing Bedrock administrators.
It does not grant admin rights, replace Bedrock MFA, or enable CLI sign-in.
The server and login UI leave it off by default. Standard sAxess is not
supported by this feature.

For an isolated lab, seed a dedicated Secret in `bedrock-system` with the
key `state.json` set to `{}`. Do not overwrite that key after seeding.
Give `bedrock-authn` `get` and `update` on that named Secret only. Pass
`--experimental-saxess-state-secret NAME` to `bedrock authn serve`.

Use `bedrock authn saxess invite USER --state-secret NAME` to create a
short-lived credential and a separate signing payload. Treat both as
sensitive. A device stays pending after mobile registration. Verify the
card address with the operator before approving it with:

```sh
bedrock authn saxess approve-device USER --state-secret NAME --device-id ID --public-key KEY
```

To remove a lost or pending device, use `bedrock authn saxess revoke-device
USER --state-secret NAME --device-id ID`. If a registration response was lost,
revoke the pending device and issue a new invite. Treat a state Secret
restored from backup as invalid for authentication: clear old credentials,
invites, and approvals before accepting traffic.

Do not enable this feature for real administrators until enrollment and
approval pass end-to-end with the intended mobile release and a real card.

## Sign-in cookies

The sign-in pages on `sso.<platform.host>` use three cookies.
`__Host-bedrock_login` binds an open sign-in to one browser.
`__Host-bedrock_upstream` lives during a sign-in at an OIDC provider.
`__Host-bedrock_session` holds the login session.
Each cookie is `HttpOnly`, `Secure` and `SameSite=Lax`, and has no `Domain`.

Other hostnames next to `sso.<platform.host>` can run applications.
Because of the `__Host-` prefix, a browser does not accept one of these
cookies from another hostname. A browser names such a request
`Sec-Fetch-Site: same-site`. `bedrock-authn` refuses a login or account
request that changes state when this header is `same-site` or
`cross-site`. A link or a redirect from another hostname to a sign-in
page or to the callback of an OIDC provider still works.

## Network exposure

The `bedrock-authn` pods carry a `NetworkPolicy`. This policy allows
HTTPS traffic from three sources only. The first source is the Traefik
pods, which carry the public `sso.<platform.host>` route. The second
source is the hosts of the cluster: the cluster's own join CIDR, the
source of a host call to the Service address such as the token-review
webhook call of the API server, and the InternalIP of each node, the
source of a host call straight to a pod on another node. The third source
is the `bedrock-proxy` pods. Nothing else can reach `bedrock-authn`
directly.

The public route also excludes `/healthz` and `/readyz`. These health
endpoints answer only inside the cluster, never on the public route.

## API tokens

Create an API token from the account page, `/login/account`. A token
has the form `brk_` plus 40 base62 characters. `bedrock-authn` stores
only the token's SHA-256 hash. You cannot recover a lost token. Create
a new one instead. A token can carry an expiry, or none. A token has all
of the user's rights, unless it has [grants](#tokens-with-grants). Use a
token with `kubectl` like any other bearer token:

```sh
kubectl --token=brk_... --server=https://api.<platform.host> get pods
```

With a private CA, add `--certificate-authority=<file>`. The file is the
answer of `https://api.<platform.host>/ca.crt`.

Set `spec.disabled: true` on a `User` to disable it. This refuses new
logins, refresh-token requests, userinfo requests and new API tokens,
all at once. It refuses the user's API tokens too: kube-apiserver keeps
a webhook answer for 30 seconds. An access token already issued keeps
working until it expires, in 10 minutes at most. A JWT access token
carries its own signature and expiry. kube-apiserver checks only that
signature and expiry. It never reads the `User` object to check
`disabled`. The same holds for a user removed from a group.

kube-apiserver checks a token only when a request starts. The
[proxy](proxy.md#open-connections), through which `kubectl` goes, closes
an open `kubectl exec`, port forward or log stream when the user loses
the right, and ends each watch after 5 minutes. A connection that goes to
the API server directly stays open until it ends.

A password change on the account page revokes all of the user's API
tokens, their other sessions and those sessions' refresh tokens. The browser
session that made the change and its refresh tokens stay signed in.

The audit log names the user and the token of each request with an API
token, in the extra of the user:

| Extra | Value |
| --- | --- |
| `iam.cloudyfolks.io/token-user` | The user of the token, as `bedrock:<user>`. |
| `iam.cloudyfolks.io/api-token` | The name of the `APIToken` in `bedrock-system`. |

### Tokens with grants

A token with grants has only the roles that the grants name. A grant is a
project and a role in it: `owner`, `editor`, `viewer` or a
[custom role](tenancy.md#custom-roles), as in a
[service account](#service-accounts). A token has at most 16 grants, one
for each project. Choose them on the account page. They cannot change
later. The account API takes them as `grants`. Without the field, the
token has every right of its user. The API refuses an empty list.

```json
{"description": "ci", "grants": [{"project": "web", "role": "viewer"}]}
```

A grant is for the Project that exists when the token is made. The
`APIToken` holds its uid in `spec.grants[].projectUID`. When the project
is deleted, the grant ends. A later project of the same name is not in
it.

Such a token is its own identity. Its user name is
`bedrock:token:<uid of the APIToken>`. Its only groups are the scope
groups `bedrock:scope:<namespace>:<role>` of its grants. It has no rights
in the cluster or in a tenant, also when its user is an administrator or
a tenant owner. It cannot make tokens.

A grant counts only while the user holds the role:

| The user | Roles that the user holds |
| --- | --- |
| In `bedrock-admins`, or an owner of the tenant or of the project | Every role. |
| Editor of the project | `editor`, `viewer` and every custom role. |
| Viewer of the project | `viewer`. |
| Member with a custom role | That role. |

The account page refuses another role with `grant_not_held`. `bedrock-authn`
checks each grant again when the API server asks about the token, so a
role that the user loses is gone from the token within 30 seconds. A
disabled user, a user that the identity provider does not confirm and an
expired token are refused. In a suspended project such a token only
reads, also when its user may suspend projects.

What a token creates stays when the token ends. A token with the role
`owner` can create [service accounts](#service-accounts).

## Service accounts

A `ServiceAccount` of `iam.cloudyfolks.io` is an identity that is not a
person. It gets tokens with the OAuth grant `client_credentials`. It is
namespaced and its short name is `bsa`. The names `serviceaccounts` and
`sa` in `kubectl` mean the ServiceAccounts of Kubernetes.

An account lives in one of two places:

- In the namespace of a project. `spec.role` is required. It is `owner`,
  `editor`, `viewer` or a [custom role](tenancy.md#custom-roles) of the
  tenant. The account has that role in this project and nothing else.
- In `bedrock-system`. `spec.groups` names its groups, without the prefix
  `bedrock:`. A group does not start with `scope:`. Only a cluster
  administrator writes these accounts.

An admission policy refuses an account in any other namespace, a role in
`bedrock-system` and groups in a project. In a project, only the owners
write accounts. Editors and viewers read them.

In a [suspended project](tenancy.md#suspend-a-tenant-or-a-project), an account still gets a token and can only read.

Kubernetes sees the account as the user `bedrock:sa:<namespace>:<name>`.
A project account is in the [scope group](tenancy.md#scope-groups) of its
role.

### Create an account

Make the secret yourself. It is `brs_` and at least 40 more characters.
Bedrock stores only its SHA-256, so keep the secret in your own secret
store. Do not put it in a Secret of the project, because editors read
those.

```sh
secret="brs_$(openssl rand -hex 24)"
hash=$(printf '%s' "$secret" | openssl dgst -sha256 -r | cut -d' ' -f1)
kubectl apply -f - <<EOF
apiVersion: iam.cloudyfolks.io/v1alpha1
kind: ServiceAccount
metadata:
  name: ci
  namespace: acme-web
spec:
  description: The deploy job.
  role: editor
  secrets:
    - sha256: $hash
EOF
```

A secret can have an `expiresAt` time.

### Get a token

```sh
printf 'client_secret=%s' "$secret" | curl --fail-with-body \
  -d grant_type=client_credentials -d client_id=acme-web/ci -d @- \
  https://sso.<platform.host>/oauth/v2/token
```

When the platform has its own CA, add `--cacert` with the file of
`https://console.<platform.host>/ca.crt`. The client ID is
`<namespace>/<name>`. The client can also send ID and secret with HTTP
basic authentication.

The answer holds an `access_token` that lives 10 minutes, and no refresh
token. Get a new token with the secret.

```sh
kubectl --kubeconfig=/dev/null --token="$token" --server=https://api.<platform.host> -n acme-web get virtualmachines
```

This call goes through the [proxy](proxy.md#kubectl-and-scripts), on
port 443. When the platform has its own CA, add
`--certificate-authority` with the CA file that `curl` uses. Do not use a
kubeconfig that holds a client certificate: the certificate wins over the
token.

Do not use port 6443 for automation. A connection to that port does not
pass the proxy, so an open `exec`, port forward, log stream or watch there
does not end when the account is stopped.

A wrong, short or expired secret, a disabled account and an unknown
account get `invalid_client`. An account whose role its project does not
have gets `invalid_grant`. `status.lastUsed` tells when the account last
got a token, to the minute.

### Rotate the secret

An account holds at most two secrets. Make a new secret and its `hash` as
above. Add the hash, move the clients, then remove the old one.

```sh
kubectl -n acme-web patch bsa ci --type json \
  -p "[{\"op\":\"add\",\"path\":\"/spec/secrets/-\",\"value\":{\"sha256\":\"$hash\"}}]"
kubectl -n acme-web patch bsa ci --type json -p '[{"op":"remove","path":"/spec/secrets/0"}]'
```

### Stop an account

```sh
kubectl -n acme-web patch bsa ci --type merge -p '{"spec":{"disabled":true}}'
```

A disabled or deleted account gets no new token. Its last token works at
the API server for 10 minutes at most. The
[proxy](proxy.md#open-connections) ends open connections of the account
that go through it sooner. It also ends such a connection when the secret
of its token is removed or expires. A connection that is open on port 6443
does not end.

An account and its secrets stay when the member who made them leaves the
project. The project owners and the tenant owners list and delete the
accounts.

## Act on behalf of a customer

One identity can serve many customers, such as the backend of a public
cloud. It names the customer of each request with the Kubernetes
impersonation extra `iam.cloudyfolks.io/on-behalf-of`. The caller
impersonates itself and adds the extra:

```sh
kubectl --token="$token" --server=https://api.<platform.host> \
  --as=bedrock:sa:bedrock-system:cloud \
  --as-group=bedrock:bedrock-admins \
  --as-user-extra=iam.cloudyfolks.io/on-behalf-of=cust-7 \
  -n acme-web get virtualmachines.compute.cloudyfolks.io
```

Name every group of the caller with `--as-group`. An impersonated user
has only the groups that the request names, and `system:authenticated`.

A cluster administrator may impersonate. Any other caller needs the
right to impersonate itself, each group that it names and the extra:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: act-for-customers
rules:
  - apiGroups: [""]
    resources: [users]
    resourceNames: ["bedrock:sa:bedrock-system:cloud"]
    verbs: [impersonate]
  - apiGroups: [""]
    resources: [groups]
    resourceNames: ["bedrock:support"]
    verbs: [impersonate]
  - apiGroups: [authentication.k8s.io]
    resources: [userextras/iam.cloudyfolks.io/on-behalf-of]
    verbs: [impersonate]
```

List only groups that the caller has. This role gives the rights of a
group whether or not the caller is a member. Remove the group from the
role when you remove it from the caller.

Bind the role to the caller with a `ClusterRoleBinding`. The value of the
extra gives no right. Bedrock does not restrict the request to the projects of
that customer: the value is what the trusted client says.

A request on behalf of a customer takes rights away. It writes nothing
in a [suspended project](tenancy.md#suspend-a-tenant-or-a-project), it
writes no Project, Network or custom role of a suspended tenant, and it
cannot suspend or resume.

The [proxy](proxy.md#impersonation) takes one value of at most 128 bytes.
It answers `400` with `invalid_on_behalf_of` to another one. A direct
connection to the API server has no such limit.

### Read the audit log

A request to the API server, such as a create or a delete, has:

- `user`: who signed in, with the extras of an [API token](#api-tokens).
- `impersonatedUser.extra`: the customer. This is so for reads too.

`impersonatedUser` has only what the request names. Read the identity of
the caller from `user`.

A [subresource](proxy.md#subresources), such as the stop of a VM, a
console, `exec`, a log or an upload, goes through the proxy. The proxy
does the work with its own service account,
`system:serviceaccount:bedrock-system:bedrock-proxy`. The `userAgent` of
the event names who it works for:

```
bedrock-proxy actor=bedrock:sa:bedrock-system:cloud on-behalf-of=cust-7
```

With an API token, `api-token=<name of the APIToken>` and
`token-user=bedrock:<user>` follow. The values are escaped as in a URL
path. Trust these fields only when `user.username` is the service account
of the proxy: any client can send any `userAgent`.

The start of a build (`buildconfigs/instantiate`) is different. The proxy
does it with the token of the caller. Its event reads like a direct
request, with `user` and `impersonatedUser`.

No audit event names a refused subresource together with its customer. The
line `proxy request` in the [log of the proxy](proxy.md#troubleshooting)
has the `path`, the `status`, the `user` and, as `onBehalfOf`, the
customer that the request names.

A platform that signs its customers in through
[OIDC](#oidc) needs no impersonation: the customer is the user.

## `kubectl bedrock login` and kubeconfig

The sign-in is a command of the kubectl plugin. `docs/kubectl-plugin.md`
tells how to install it.

```sh
kubectl bedrock login --server https://sso.<platform.host>
```

By default, this runs the device flow. It prints a URL and a short
code. Open the URL on any device, sign in and enter the code. Add
`--browser` to open a local browser instead and complete an
authorization-code exchange on a loopback port. Either way,
`kubectl bedrock login` caches the tokens under `~/.config/bedrock/tokens/` and
refreshes them until you revoke them.

```sh
kubectl bedrock login --server https://sso.<platform.host> --write-kubeconfig
```

This command writes a context named `bedrock` into the file of
`--kubeconfig`, else into the first file of `$KUBECONFIG`, else into
`~/.kube/config`. It makes this context the current one. Use
`--write-kubeconfig=<path>` to write another file instead. The written
cluster is
`https://api.<platform.host>`, the [proxy](proxy.md#kubectl-and-scripts),
with the CA of its certificate. The user config runs
`kubectl-bedrock login --server <issuer> --exec-credential` for every
`kubectl` call, plus `--ca-file <path>` when the login used one.
`kubectl` also hands the CA of the cluster to the plugin. This
way, `kubectl` always uses a fresh access token, and nothing long-lived
sits in the kubeconfig file itself. Parallel calls wait for each other,
so they spend each refresh token once.

A call needs a new sign-in only when there is no refresh token or
`bedrock-authn` refuses it. On a terminal it then shows the device code.
Without a terminal, as in a script or a CI job, it fails at once and says
to run `kubectl bedrock login`. With a private
CA, the command that it names carries `--ca-file` with the CA of the
kubeconfig. When a renewal fails for another reason,
the call fails and the next call tries again. `kubectl bedrock login`
without `--exec-credential` starts a new sign-in after any failed renewal.

`--write-kubeconfig=false` skips this write. This is also the default
when you leave the flag out and give no `--kubeconfig`. When the target
path is a symlink, `kubectl bedrock login` follows it and writes the
merged kubeconfig at the symlink's target, not over the symlink itself.

## Token exchange for other services

A Dadehat service may want to trust a Bedrock sign-in so the user does
not sign in twice. Register an `OAuthClient` with the grant type
`urn:ietf:params:oauth:grant-type:token-exchange` and the client's own
audiences:

```yaml
apiVersion: iam.cloudyfolks.io/v1alpha1
kind: OAuthClient
metadata:
  name: dadehat-service
  namespace: bedrock-system
spec:
  clientID: dadehat-service
  public: false
  redirectURIs: []
  grantTypes:
    - urn:ietf:params:oauth:grant-type:token-exchange
  secretRef: dadehat-service-client
  tokenExchange:
    audiences:
      - dadehat-service
```

The service sends a user's Bedrock access token as `subject_token`,
with its own client credentials, to `/oauth/v2/token`. Bedrock returns
a new access token for the service's own audience. The new token
carries the same subject and groups, plus an `act` claim naming the
calling client. The new token lives no longer than the original and
carries no refresh token. The `subject_token` must carry the audience `bedrock`, so
it must come from `bedrock-cli` or `bedrock-console`.

## `bedrock authn reset-password`

Run this on a controller, with `admin.conf` available:

```sh
bedrock authn reset-password <username>
```

This command prints a new password once, clears any lock on the user,
and revokes the user's API tokens, refresh tokens and sessions. It refuses LDAP and
OIDC users, because their password lives upstream, not in Bedrock.

## Upgrade from an earlier release

A cluster from a release without Bedrock authn has no `admin` user after
the operator of a release with authn applies its release. The operator creates the platform CA and the webhook token.
The agent on each controller then adds the kube-apiserver flags. Then
the agent waits for a restart grant from the operator. The operator
gives one grant at a time, so only one `k0scontroller` restarts at a
time. A grant is the annotation `bedrock.cloudyfolks.io/authn-restart` on
the `Host`. It holds the grant time and lasts 15 minutes. The operator
removes it when the restart is done or the time is over.

1. Wait until the operator has applied the release (the condition `Progressing` of the Cluster is `False`).
2. On one controller, run this command once:

   ```sh
   bedrock authn create-admin
   ```

3. Keep the password. The command prints it only one time.
4. Sign in as `admin` with `kubectl bedrock login --server https://sso.<host>`.

If `admin` already has a password, the command prints `admin exists` and
changes nothing. To get a new password, use
`bedrock authn reset-password admin`.

## Changing `platform.host`

Make the new issuer name resolve to the cluster VIP on each control-plane
host. Then change the setting.

```sh
kubectl patch setting platform.host --type merge -p '{"spec":{"value":"<domain>"}}'
```

A cluster that was installed before the domain became required can have
an empty `platform.host`. For such a cluster, the platform and authn
components report `PlatformHostNotSet` and render nothing. Run the
command above to fix it.

kube-apiserver reloads `authentication.yaml` while it runs. It starts to
verify tokens for the new issuer after discovery succeeds. Sign in with
the new domain and check that the access token can make a Kubernetes API
request.

kube-apiserver reads `webhook.kubeconfig` only when it starts. A change
there needs a restart of `k0scontroller`. The operator grants the
restarts one at a time, and the agent on each controller restarts
`k0scontroller` when it holds a grant. Until that restart,
`Host.status.authn.webhookRestartPending` is `true` on the affected
controllers, and `brk_` API tokens on those controllers keep using the
previous webhook URL.

## The webhook bearer

kube-apiserver sends a bearer with each token review. The Secret
`bedrock-authn-webhook-token` in `bedrock-system` holds it under `token`.
While it changes, the Secret also holds the old one under `previous`, and
`bedrock-authn` accepts both.

The agent on each controller writes the bearer to
`/etc/bedrock/authn/webhook-token`. `webhook.kubeconfig` names that file,
and kube-apiserver reads it again within a minute. A new bearer needs no
restart of k0s. The operator removes `previous` when every controller has
had the new file for 5 minutes. A controller that is down or waits for a
restart keeps `previous` in place.

The operator changes the bearer when it grants a
[certificate renewal](runbooks/renew-certificates.md), at most once in 30
days. With `certificates.auto-renew` `false`, it does not.

To change the bearer at once, check that the Secret holds no `previous`,
then run this on a controller:

```sh
old=$(kubectl -n bedrock-system get secret bedrock-authn-webhook-token -o jsonpath='{.data.token}')
new=$(LC_ALL=C tr -dc 'a-zA-Z0-9' </dev/urandom | head -c 32 | base64)
kubectl -n bedrock-system patch secret bedrock-authn-webhook-token --type merge \
  -p "{\"data\":{\"previous\":\"$old\",\"token\":\"$new\"}}"
```

The change is complete when this command prints nothing:

```sh
kubectl -n bedrock-system get secret bedrock-authn-webhook-token -o jsonpath='{.data.previous}'
```

A controller join token carries the bearer. A controller that joins with a
token from before a change uses the old bearer until its agent writes the
new one.
