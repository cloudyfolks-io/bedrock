# Run sAxess with the real app and card

The end-to-end test proves the [sAxess add-on](../addons.md#saxess) with a fake
phone and a software card key. It does not prove that the sAxess Pro app and a
real card work with it. Run this once on a real installation and write down the
results. The built-in sAxess sign-in stays until this run passes.

The second part says what to do when a phone or a card is lost, or when the
add-on is compromised.

## Before you start

- Keep a second administrator who signs in with a password and TOTP. Do not use
  that account in this run.
- Get `admin.conf` on a controller. It can always remove a method from a user.
- Publish the DNS record `saxess.<platform.host>`.
- Check that the phone trusts the certificate of that address. With
  `platform.tls-mode` `SelfSigned`, install the CA on the phone:

  ```sh
  kubectl -n cert-manager get secret bedrock-ca -o jsonpath='{.data.ca\.crt}' | base64 -d > bedrock-ca.crt
  ```

- Write down the app name and version, the phone model and system version, and
  the card type.

## 1. Turn the add-on on

```sh
kubectl patch addon saxess --type merge -p '{"spec":{"enabled":true}}'
kubectl -n saxess rollout status deploy/saxess
```

Apply the `FactorProvider` of
[Sign-in with an outside method](../authn.md#sign-in-with-an-outside-method).
Add `second-factor` to `uses`, so that the run covers both uses:

```yaml
  uses: [sign-in, second-factor]
```

## 2. Add the device

Make a test user in `bedrock-admins` with an email address and a local
password.

1. Sign in as that user and open `https://sso.<platform.host>/login/account`.
2. Select Set up for sAxess Pro and give the password. The page shows the
   server, an invite token, an invite payload and a QR code.
3. In the app, add an account with these values. The invite lasts ten minutes.
4. List the devices:

   ```sh
   kubectl -n saxess exec deploy/saxess -- /bedrock saxess devices
   ```

5. Compare the public key in the list with the address of the card. When they
   are the same, approve the device:

   ```sh
   kubectl -n saxess exec deploy/saxess -- /bedrock saxess approve <device-id> --public-key <address>
   ```

6. Select Confirm on the account page. Keep the recovery codes.

Write down:

- Does the app take another base address than its own? How: typed, or scanned?
- Does the app read the QR code? It holds the token and the payload, not the
  server.
- Does the registration work? The app signs the invite payload with the card.
  When the device does not show in the list, the signature format or a path of
  the app may differ.
- Does the app show the card address, and is it the one in the list?

## 3. Sign in

Use the console at `https://console.<platform.host>` in a private window.

1. Without a password: enter the username and select sAxess Pro. The page shows
   a match code. Approve on the phone, then select Check approval.
2. As the second factor: enter the username and the password, then select
   sAxess Pro. Approve on the phone, then select Check approval.

Write down for each:

- Does the app show the request? After how many seconds? Does it need a refresh?
- Does it show the title of the notification? It is `Sign-in request` for the
  first use and `Second factor request` for the second.
- Does it show the text? It is `Code NNNN. Approve only if your screen shows
  this code.` Is the code the one on the page?
- Does the approval work? The app signs a payload with the card.

## 4. What must fail

| Step | Expected | Write down |
| --- | --- | --- |
| Start a sign-in and approve nothing for two minutes. | The page says that the request expired. | What the app still shows. |
| Approve with another card. | The app reports an error. The page keeps waiting. | The message of the app. |
| Deny a request, when the app has a button for it. | The add-on has no path to deny. | What the app sends and shows. |
| Revoke the device, then start a sign-in. | No request reaches the phone. The page waits and then says that the request expired. | What the app shows. |

```sh
kubectl -n saxess exec deploy/saxess -- /bedrock saxess revoke <device-id>
```

## 5. Clean up

Delete the test user and its `Credential` objects, or keep them for a later run.
To turn the add-on off again:

```sh
kubectl -n bedrock-system delete factorprovider saxess
kubectl patch addon saxess --type merge -p '{"spec":{"enabled":false}}'
```

The run passes when the app took the address of the installation, registered the
device and approved both uses with the real card, and the page and the phone
showed the same code. When the app does not show the code, record it: the code
is then no defence against an approval of another person's request.

## A phone is lost

1. Revoke its device. Its approvals stop counting at once.

   ```sh
   kubectl -n saxess exec deploy/saxess -- /bedrock saxess devices
   kubectl -n saxess exec deploy/saxess -- /bedrock saxess revoke <device-id>
   ```

2. The user signs in with the password. When sAxess is the only second factor of
   the user, the user needs a recovery code, too. Without one, remove the method
   from the user:

   ```sh
   kubectl -n bedrock-system delete credential <user>-saxess
   ```

   Without this `Credential` the user signs in with the password alone, also
   with recovery codes left. To prevent that, require a second factor first:
   `spec.requireSecondFactor` on a group of the user, or the Setting
   `authn.require-second-factor`. The next sign-in then sets up TOTP.

3. The user adds the new phone on the account page, as in step 2 above. With the
   `Credential` still there, the button is Add a device.

`<user>` is the name of the `User` object. Find it with
`kubectl -n bedrock-system get users`.

## A card is lost

1. List the devices and revoke every device whose public key is the address of
   the lost card.
2. Look at the sessions of the user. End the ones that the user does not know,
   on the account page or as in the next section.
3. The user adds a device with the new card. An administrator checks the new
   address with the user before the approval.

## The add-on may be compromised

Treat this as a compromise of the cluster when the provider has the use
`sign-in`: whoever controls the add-on could sign in as every enrolled user of
its groups, without a password. With `second-factor` alone, the attacker also
needs the password.

First stop the add-on. These two commands work with `admin.conf`:

```sh
kubectl -n bedrock-system delete factorprovider saxess
kubectl patch addon saxess --type merge -p '{"spec":{"enabled":false}}'
```

From now on, users with sAxess as a second factor sign in with TOTP or a
recovery code, or not at all. Sessions and tokens that already exist stay.

Then list the users who have the method, and keep the list:

```sh
kubectl -n bedrock-system get credentials -o custom-columns=USER:.spec.userRef,METHOD:.spec.method,CREATED:.metadata.creationTimestamp | grep -w saxess
```

Work with `admin.conf`: the next steps disable users, maybe every
administrator. For each user of the list, keep a copy of the sessions, which
show the time and the address of each sign-in. Then end all access:

```sh
user=<user>
kubectl -n bedrock-system get sessions --field-selector spec.userRef=$user -o yaml > sessions-$user.yaml
kubectl -n bedrock-system patch user $user --type merge -p '{"spec":{"disabled":true}}'
kubectl -n bedrock-system delete sessions,refreshtokens,apitokens --field-selector spec.userRef=$user
kubectl -n bedrock-system delete credential $user-saxess
```

The attacker may have added a way back in during a sign-in:

- **TOTP.** Delete `<user>-totp` and `<user>-recovery` when they were created in
  the time in question, or when you are not sure. The user sets TOTP up again.

  ```sh
  kubectl -n bedrock-system delete credential $user-totp $user-recovery --ignore-not-found
  ```

- **Passwords.** For a local user, run `bedrock authn reset-password <username>`
  on a controller and hand the new password over in a safe way. It refuses LDAP
  and OIDC users: change their password, and end their sessions there, at the
  directory or the identity provider that holds the account.
- **New objects.** For administrators, look for new `users`, `groups`,
  `serviceaccounts.iam.cloudyfolks.io`, `oauthclients`, `identityproviders`,
  `factorproviders` and role bindings. The
  [audit log](../addons.md#audit) shows the changes to the cluster.

Without the `<user>-saxess` `Credential` the user signs in with the password
alone, also with recovery codes left. LDAP and OIDC users still have their old
password unless it was changed at the source. So require a second factor before
you enable a user: set `spec.requireSecondFactor: true` on a group of the user,
or set the Setting `authn.require-second-factor` to `true`. A user without TOTP
then sets it up at the next sign-in. An OIDC user whose provider reports a second
factor is not asked ([Second-factor policy](../authn.md#second-factor-policy)).

Enable a user again when this is done:

```sh
kubectl -n bedrock-system patch user $user --type merge -p '{"spec":{"disabled":false}}'
```

Before you use the add-on again, find how it was compromised. Do not trust its
data: delete its state and its server key, so that every user adds a device
again.

```sh
kubectl -n saxess delete secret saxess-state saxess-tls
```

Turn the add-on on and apply the `FactorProvider` only after that.

A restore of etcd from before these steps brings removed devices, `Credential`
objects and sessions back. Do the steps again after such a restore.
