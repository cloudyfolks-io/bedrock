import type { FakeRoute } from "./fakeApi";
import { loadCrds } from "./crds";
import { bedrockGroups } from "../api/groups";

export function schemaName(group: string, kind: string): string {
  return `${group.split(".").reverse().join(".")}.v1alpha1.${kind}`;
}

export function openApiRoutes(): Record<string, FakeRoute> {
  const crds = loadCrds();
  const paths: Record<string, { serverRelativeURL: string }> = {};
  const routes: Record<string, FakeRoute> = { "GET /openapi/v3": { body: { paths } } };
  for (const group of bedrockGroups) {
    const schemas = Object.fromEntries(crds.filter((crd) => crd.group === group).map((crd) => [schemaName(group, crd.kind), crd.schema]));
    paths[`apis/${group}/v1alpha1`] = { serverRelativeURL: `/openapi/v3/apis/${group}/v1alpha1?hash=abc` };
    routes[`GET /openapi/v3/apis/${group}/v1alpha1`] = { body: { components: { schemas } } };
  }
  return routes;
}
