# Object storage

## What you get

Bedrock runs one shared Ceph object store. Its name is `bedrock-rgw`.
The store speaks the S3 protocol and the IAM protocol.

Each project has one account in the store.
Bedrock makes the account when the first user or bucket of the project appears.
Bedrock keeps the root key of the account in the `rook-ceph` namespace.
A project member cannot read this key.

Each `BucketUser` is one IAM user of the account of its project.
A user has one key pair and one inline policy.
Each `Bucket` is one S3 bucket of the account.
A bucket name is unique in the whole store.

## Create a user

Create the user in a project namespace.

```yaml
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: BucketUser
metadata:
  name: app
  namespace: acme-prod
spec:
  displayName: App
  permission: readWrite
  buckets: [data, logs]
```

`permission` is required. It is `read` or `readWrite`.
`buckets` lists names of `Bucket` objects in the same namespace.
An empty list, or no list, gives access to every bucket of the project.
The user sees a new bucket after Bedrock rebuilds its policy.
The user loses a bucket when the bucket goes away.
Set `suspended: true` to block the keys of the user. Set it to `false` to restore them.
The keys of every user are also blocked while the project is [suspended](tenancy.md#suspend-a-tenant-or-a-project). The condition `Ready` then has the reason `ProjectSuspended`, or `BlockFailed` when the block cannot be written; the operator tries again.
A bucket whose policy allows everyone still serves requests without a key.

When the user is ready, `status.credentialsSecret` holds the name of a Secret.
The name is `<user name>-s3`. The Secret is in the same namespace.
It has the keys `AccessKey`, `SecretKey` and `Endpoint`.

```sh
kubectl -n acme-prod get secret app-s3 -o jsonpath='{.data.AccessKey}' | base64 -d
kubectl -n acme-prod get secret app-s3 -o jsonpath='{.data.SecretKey}' | base64 -d
```

The store user id is `<namespace>.<name>`. Two projects can use the same user name.

### Adopt an existing user

An administrator can bind a user to an RGW user that exists already, so the S3 keys of the customer stay the same.
Set the annotation `bedrock.cloudyfolks.io/adopt-rgw-user: <RGW user name>` on the `BucketUser` when you create it.
Only `bedrock:bedrock-admins` can set it, only at the create, and it cannot change afterwards.
Bedrock proves the ownership before it acts.
The account of the project must hold the user, which Bedrock checks with the IAM call `GetUser` and the root key of that account.
No other object may hold the Rook user of that name.
If the account holds no such user, the condition `Ready` shows `AdoptUserNotFound`.
If another object holds the user, it shows `UserClaimed`.
In both cases Bedrock changes nothing.
After the proof, Bedrock makes the Rook user with the name of the RGW user, keeps its access keys, and writes them into the Secret `<name>-s3` as always.
`status.arn` and the inline policy use the RGW user name.

> **Warning:** Deleting an adopted `BucketUser` deletes the RGW user and its access keys, the same as for any other user.
> Anything that still uses those keys stops working.
> Before you delete the object, move every client to other keys.

### The principal

`status.arn` holds the IAM principal of the user.
It has the form `arn:aws:iam::<account id>:user/<namespace>.<name>`.
Use it in a bucket policy of a bucket in the same account.

### The policy of a user

Bedrock writes one inline policy named `access`.
The first statement allows `s3:ListAllMyBuckets`.
The second statement allows the read actions, or the read and write actions, on the buckets in scope.
You cannot edit this policy. Bedrock replaces it when it differs from the spec.

## Create a bucket

```yaml
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: Bucket
metadata:
  name: data
  namespace: acme-prod
spec:
  bucketName: acme-data
  versioning: true
  corsOrigins: ["https://app.example.com"]
  forceDestroy: false
  quota:
    bytes: 512Mi
    objects: 100000
```

`bucketName` is optional and you cannot change it.
It has 3 to 63 characters: lowercase letters, digits and hyphens.
It starts and ends with a letter or a digit.
Without `bucketName`, the bucket name is `<namespace>-<name>`, cut to 63 characters.
When the bucket is ready, `status.bucketName` holds the name and `status.endpoint` holds the S3 endpoint.

A bucket that exists in your account is adopted. Bedrock does not make it again.

Bedrock refuses a bucket name in these cases.

| Reason | Meaning |
|---|---|
| `NameInvalid` | The name does not follow the S3 rules. |
| `NameReserved` | The name is reserved. See the Settings below. |
| `NameTaken` | Another project, or another bucket of this project, has the name. A bucket that is being deleted keeps its name until Bedrock removes it. |
| `BucketLimit` | The project already holds `objectstorage.max-buckets` buckets. |

The quota applies after create and when you change it.
The condition `QuotaApplied` shows `Applied` when the store has the values.
`status.usage` shows `bytes`, `objects` and `sampledAt`. Bedrock refreshes it every 5 minutes.

`corsOrigins` and the Setting `objectstorage.cors-origins` are merged into the CORS rules of the bucket.

You can add a bucket `policy`. It must be a JSON document with a `Statement` list.
It must not be larger than 20480 bytes.
If the policy is not valid, the bucket shows the reason `PolicyInvalid`.
If the store refuses the policy, the bucket shows the reason `PolicyRejected`.

## Settings

| Setting | Default | Use |
|---|---|---|
| `objectstorage.reserved-bucket-names` | `admin` | Names that tenants cannot use. |
| `objectstorage.reserved-bucket-prefixes` | empty | Prefixes that tenants cannot use. |
| `objectstorage.cors-origins` | empty | Web origins that every bucket allows. |
| `objectstorage.max-buckets` | `100` | Buckets for each project. |
| `objectstorage.public-host` | empty | DNS name of the public HTTPS endpoint. |
| `objectstorage.public-aliases` | empty | More DNS names for the public endpoint. |
| `objectstorage.tls-secret` | empty | TLS Secret in the namespace `rook-ceph` for the public endpoint. |
| `objectstorage.rate-limit` | `200,400` | Requests for each second that one source address may send to the public endpoint, as average,burst. The value `off` turns the limit off. |

A user of the group `bedrock:bedrock-admins` can make a bucket with a reserved name.
The administrator sets the annotation `bedrock.cloudyfolks.io/reserved-name-approved: "true"` on the bucket.

## Use the bucket

Use path-style addressing and the region `us-east-1`.

```sh
export AWS_ACCESS_KEY_ID=<AccessKey>
export AWS_SECRET_ACCESS_KEY=<SecretKey>
export AWS_DEFAULT_REGION=us-east-1
aws configure set default.s3.addressing_style path
aws --endpoint-url <Endpoint> s3 cp ./file.txt s3://<bucketName>/file.txt
```

## Public endpoint

Without `objectstorage.public-host`, the endpoint is `http://rook-ceph-rgw-bedrock-rgw.rook-ceph.svc:80`.
It works inside the cluster only.

With `objectstorage.public-host`, Bedrock makes a certificate and a Traefik route for the host and its aliases.
The endpoint in `status.endpoint` is `https://<public-host>`.
The route also accepts `<bucket>.<host>` for each host, for virtual-host addressing.
Bedrock makes this match in its own Traefik route `objectstorage-public-wildcard` with priority 1, so any other route wins over it.
Bedrock refuses `objectstorage.public-host` and `objectstorage.public-aliases` when a name is equal to, or a parent of, `registry.host`, `registry.cache-host`, `saxess.host` or `platform.host`.
Rook gives the same names to the object store, so the store finds the bucket in the host name.
With the TLS mode `SelfSigned` or `Custom`, the certificate holds `*.<host>` for each host.
Let's Encrypt cannot issue a wildcard name with the solver `http01`.
With the TLS mode `LetsEncrypt`, the certificate holds the plain hosts only, and a virtual-host request fails the TLS check.
To serve virtual-host requests in that mode, make a TLS Secret that holds `<host>` and `*.<host>` for each host in the namespace `rook-ceph`.
Then set `objectstorage.tls-secret` to its name.
Bedrock then makes no Certificate, deletes the one it made before, and the route uses your Secret.
Bedrock deletes only a Certificate that has its own labels.
If the Secret does not exist in `rook-ceph`, Bedrock writes a log line and Traefik serves its default certificate.
Bedrock never exposes the admin API.

## Delete

Delete a user to remove its keys and its policy.
A project keeps its account until you delete the project.

An administrator can make a project take over an account that exists already, for example an account of an older install named `<env>-<project>`.
Set the annotation `bedrock.cloudyfolks.io/object-storage-account: <account name>` on the namespace of the project, before the first bucket or user.
Only `bedrock:bedrock-admins` can set it, and it cannot change afterwards.
Bedrock writes the name into the Rook account.
If another project holds that account name, the condition `Ready` of every bucket and user shows `AccountNameTaken`, and Bedrock makes no object.
A bucket that this account owns passes the ownership proof of Bedrock, because the proof reads the owner of the bucket and compares it with the account of the project.
So its name does not give `NameTaken`.

A bucket with objects stays in `Terminating`.
Its condition `Ready` shows the reason `NotEmpty` and the number of objects.
Set `forceDestroy: true` to delete the objects and the bucket.
Deleting a project deletes all of its buckets with their objects.
This cannot be undone.

## Objects of an older release

An older release made users and buckets with a different model.
These objects show `Ready=False` with the reason `LegacyUser` or `LegacyBucket`.
Bedrock does not delete their data.
Delete the object and create it again to use the new model.

## Limits

You cannot change the name of a bucket. Create a new bucket.
Versioning cannot go back to never-versioned. Setting `versioning: false` suspends it.
A tenant VM runs in a private network. It cannot reach the in-cluster endpoint.
The store uses replication. Erasure coding is not available.
Lifecycle rules and notifications are not available.
All buckets share one failure domain.

## Operations

```sh
kubectl -n rook-ceph get cephobjectstore bedrock-rgw
kubectl -n rook-ceph get pods -l app=rook-ceph-rgw
kubectl -n rook-ceph get cephobjectstoreaccount
kubectl -n rook-ceph get cephobjectstoreuser
```
