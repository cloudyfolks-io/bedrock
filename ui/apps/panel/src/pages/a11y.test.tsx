import { waitFor } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import type { KubeList } from "../api/types";
import { primaryDefinitionsFor, definitions } from "../resources/registry";
import { AppRoutes } from "../shell/routes";
import type { FakeRoute } from "../test/fakeApi";
import { axeViolations } from "../test/axe";
import { renderPanel } from "../test/renderPanel";
import type { Locale } from "../i18n";
import { apiRoot } from "../api/groups";

const fixtures = import.meta.glob("../fixtures/*.json", { eager: true, import: "default" }) as Record<string, KubeList>;
const projects = { projects: [{ name: "web", displayName: "Web", tenant: "acme", namespace: "acme-web" }] };

function apiRoutes(): Record<string, FakeRoute> {
  const routes: Record<string, FakeRoute> = {
    "GET /proxy/v1/projects": { body: projects },
    "GET /proxy/v1/projects/web/networks": { body: fixtures["../fixtures/networks.json"] },
    [`GET /apis/compute.cloudyfolks.io/v1alpha1/virtualmachines`]: { body: fixtures["../fixtures/virtualmachines.json"] },
  };
  for (const def of definitions) {
    const list = fixtures[`../fixtures/${def.plural}.json`];
    const path = def.scope === "Namespaced" ? `${apiRoot(def.plural)}/namespaces/acme-web/${def.plural}` : `${apiRoot(def.plural)}/${def.plural}`;
    routes[`GET ${path}`] = { body: list };
  }
  return routes;
}

const paths = ["/admin/overview", "/admin/inventory", ...primaryDefinitionsFor("admin").map((def) => `/admin/${def.path}`), ...primaryDefinitionsFor("project").map((def) => `/p/web/${def.path}`), "/account"];

describe("every page", () => {
  for (const locale of ["en", "ar"] as Locale[]) {
    for (const path of paths) {
      it(`TestEveryPageHasNoAxeViolations ${path} in ${locale}`, async () => {
        const { container } = renderPanel(<AppRoutes />, { route: path, locale, api: apiRoutes() });
        await waitFor(() => expect(container.querySelector("main h1")).toBeTruthy());
        await waitFor(() => expect(container.querySelector("main .br-spinner")).toBeNull());
        await new Promise((resolve) => setTimeout(resolve, 50));
        expect(await axeViolations(container)).toEqual([]);
      });
    }
  }
});
