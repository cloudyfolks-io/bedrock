import { screen } from "@testing-library/react";
import type userEvent from "@testing-library/user-event";
import { Outlet, useLocation } from "react-router";
import type { ReactElement } from "react";
import type { Check, KubeList } from "../api/types";
import clusterimages from "../fixtures/clusterimages.json";
import images from "../fixtures/images.json";
import securitygroups from "../fixtures/securitygroups.json";
import sshkeys from "../fixtures/sshkeys.json";
import subnets from "../fixtures/subnets.json";
import virtualmachines from "../fixtures/virtualmachines.json";
import volumes from "../fixtures/volumes.json";
import type { FakeRoute } from "../test/fakeApi";
import { renderPanel, type RenderOptions } from "../test/renderPanel";

const projects = { projects: [{ name: "web", displayName: "Web", tenant: "acme", namespace: "acme-web" }] };
const asList = (value: unknown) => value as KubeList;

function Path() {
  const location = useLocation();
  return <span data-testid="path">{location.pathname + location.search}</span>;
}

export function wizardApi(extra: Record<string, FakeRoute> = {}): Record<string, FakeRoute> {
  return {
    "GET /proxy/v1/projects": { body: projects },
    [`GET /apis/compute.cloudyfolks.io/v1alpha1/namespaces/acme-web/images`]: { body: asList(images) },
    [`GET /apis/compute.cloudyfolks.io/v1alpha1/clusterimages`]: { body: asList(clusterimages) },
    [`GET /apis/compute.cloudyfolks.io/v1alpha1/namespaces/acme-web/virtualmachines`]: { body: asList(virtualmachines) },
    [`GET /apis/network.cloudyfolks.io/v1alpha1/namespaces/acme-web/subnets`]: { body: asList(subnets) },
    [`GET /apis/network.cloudyfolks.io/v1alpha1/namespaces/acme-web/securitygroups`]: { body: asList(securitygroups) },
    [`GET /apis/compute.cloudyfolks.io/v1alpha1/namespaces/acme-web/sshkeys`]: { body: asList(sshkeys) },
    [`GET /apis/storage.cloudyfolks.io/v1alpha1/namespaces/acme-web/volumes`]: { body: asList(volumes) },
    "GET /apis/storage.cloudyfolks.io/v1alpha1/volumetypes": { body: { items: [] } },
    "GET /apis/instancetype.kubevirt.io/v1beta1/virtualmachineclusterinstancetypes": { status: 403, body: { error: "forbidden" } },
    [`GET /apis/iam.cloudyfolks.io/v1alpha1/projects/web`]: { body: { metadata: { name: "web" }, status: { namespace: "acme-web", subnet: "default" } } },
    ...extra,
  };
}

export function renderWizard(element: ReactElement, path: string, options: { api?: Record<string, FakeRoute>; allow?: (check: Check) => boolean; locale?: RenderOptions["locale"] } = {}) {
  return renderPanel(
    [{
      element: <><Outlet /><Path /></>,
      children: [{ path, element }, { path: "*", element: <span>elsewhere</span> }],
    }],
    { route: path.replace(":project", "web"), ...(options.allow ? { allow: options.allow } : {}), ...(options.locale ? { locale: options.locale } : {}), api: wizardApi(options.api) },
  );
}

export async function choose(user: ReturnType<typeof userEvent.setup>, label: RegExp | string, option: RegExp | string) {
  await user.click(await screen.findByRole("combobox", { name: label }));
  await user.click(await screen.findByRole("option", { name: option }));
}
