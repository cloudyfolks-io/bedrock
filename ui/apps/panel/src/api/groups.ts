export const bedrockGroups: readonly string[] = [
  "platform.cloudyfolks.io",
  "iam.cloudyfolks.io",
  "compute.cloudyfolks.io",
  "network.cloudyfolks.io",
  "storage.cloudyfolks.io",
  "database.cloudyfolks.io",
  "registry.cloudyfolks.io",
];

const groups: Record<string, string> = {
  addons: "platform.cloudyfolks.io",
  apitokens: "iam.cloudyfolks.io",
  authcodes: "iam.cloudyfolks.io",
  authrequests: "iam.cloudyfolks.io",
  buckets: "storage.cloudyfolks.io",
  bucketusers: "storage.cloudyfolks.io",
  buildconfigs: "compute.cloudyfolks.io",
  builds: "compute.cloudyfolks.io",
  clusterconfigs: "platform.cloudyfolks.io",
  clusterimages: "compute.cloudyfolks.io",
  clusters: "platform.cloudyfolks.io",
  containers: "compute.cloudyfolks.io",
  credentials: "iam.cloudyfolks.io",
  databaseclasses: "database.cloudyfolks.io",
  databases: "database.cloudyfolks.io",
  databaseschemas: "database.cloudyfolks.io",
  databaseusers: "database.cloudyfolks.io",
  databaseversions: "database.cloudyfolks.io",
  devicerequests: "iam.cloudyfolks.io",
  dnszones: "network.cloudyfolks.io",
  elasticips: "network.cloudyfolks.io",
  factorproviders: "iam.cloudyfolks.io",
  fileshares: "storage.cloudyfolks.io",
  groups: "iam.cloudyfolks.io",
  hosts: "platform.cloudyfolks.io",
  identityproviders: "iam.cloudyfolks.io",
  images: "compute.cloudyfolks.io",
  internetgateways: "network.cloudyfolks.io",
  kubernetesclusters: "compute.cloudyfolks.io",
  loadbalancers: "network.cloudyfolks.io",
  networkpeerings: "network.cloudyfolks.io",
  networks: "network.cloudyfolks.io",
  oauthclients: "iam.cloudyfolks.io",
  projects: "iam.cloudyfolks.io",
  refreshtokens: "iam.cloudyfolks.io",
  registries: "registry.cloudyfolks.io",
  registrycredentials: "registry.cloudyfolks.io",
  roles: "iam.cloudyfolks.io",
  securitygroups: "network.cloudyfolks.io",
  serviceaccounts: "iam.cloudyfolks.io",
  sessions: "iam.cloudyfolks.io",
  settings: "platform.cloudyfolks.io",
  signingkeys: "iam.cloudyfolks.io",
  sshkeys: "compute.cloudyfolks.io",
  subnets: "network.cloudyfolks.io",
  tenants: "iam.cloudyfolks.io",
  users: "iam.cloudyfolks.io",
  virtualmachinebackups: "storage.cloudyfolks.io",
  virtualmachinerestores: "storage.cloudyfolks.io",
  virtualmachines: "compute.cloudyfolks.io",
  volumes: "storage.cloudyfolks.io",
  volumesnapshots: "storage.cloudyfolks.io",
  volumetypes: "storage.cloudyfolks.io",
};

export function groupOf(plural: string): string {
  const group = groups[plural];
  if (group === undefined) {
    throw new Error(`no API group serves ${plural}`);
  }
  return group;
}

export function apiRoot(plural: string): string {
  return `/apis/${groupOf(plural)}/v1alpha1`;
}
