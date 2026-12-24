import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Route, Routes } from "react-router";
import { describe, expect, it } from "vitest";
import type { KubeList, KubeObject } from "../../api/types";
import projects from "../../fixtures/projects.json";
import tenants from "../../fixtures/tenants.json";
import { openApiRoutes } from "../../test/openapi";
import { renderPanel, type RenderOptions } from "../../test/renderPanel";
import TenantDetailPage from "./TenantDetailPage";

const [acme, beta] = (tenants as unknown as KubeList).items as [KubeObject, KubeObject];

function render(tenant = acme, locale: RenderOptions["locale"] = "en") {
  return renderPanel(
    <Routes>
      <Route path="/admin/tenants/:name" element={<TenantDetailPage />} />
    </Routes>,
    {
      route: `/admin/tenants/${tenant.metadata.name}`,
      locale,
      api: {
        ...openApiRoutes(),
        [`GET /apis/iam.cloudyfolks.io/v1alpha1/tenants/${tenant.metadata.name}`]: { body: tenant },
        [`GET /apis/iam.cloudyfolks.io/v1alpha1/projects`]: { body: projects as unknown as KubeList },
        [`GET /apis/iam.cloudyfolks.io/v1alpha1/projects/web`]: { body: (projects as unknown as KubeList).items[1] },
        [`DELETE /apis/iam.cloudyfolks.io/v1alpha1/projects/web`]: { body: {} },
      },
    },
  );
}

describe("TenantDetailPage", () => {
  it("shows the tenant, quota use and its projects", async () => {
    render();
    expect(await screen.findByRole("heading", { level: 1, name: "Acme Corp" })).toBeTruthy();
    expect(screen.getByText("10.100.0.0/16")).toBeTruthy();
    const bars = screen.getAllByRole("progressbar");
    expect(bars.length).toBeGreaterThan(0);
    expect(screen.getByRole("progressbar", { name: "CPU cores: 12 / 64" }).getAttribute("aria-valuenow")).toBe("12");
    expect(screen.getByRole("progressbar", { name: "Memory: 48 GiB / 256 GiB" })).toBeTruthy();
    expect(screen.getByRole("progressbar", { name: "Elastic IPs: 1 / 4" })).toBeTruthy();
    const table = screen.getByRole("table", { name: "Projects" });
    expect(within(table).getByText("web")).toBeTruthy();
    expect(within(table).getByText("acme-db")).toBeTruthy();
  });

  it("formats tenant quota numbers in Persian", async () => {
    render(acme, "fa");
    expect(await screen.findByRole("progressbar", { name: /۱۲.*۶۴/ })).toBeTruthy();
    expect(screen.getByRole("progressbar", { name: /۴۸.*۲۵۶/ })).toBeTruthy();
  });

  it.each([
    ["en", "File storage: 256 GiB / 1 TiB"],
    ["fa", /^فضای فایل: ۲۵۶/],
    ["ar", /^تخزين الملفات: /],
  ] as const)("shows the file storage ceiling in bytes (%s)", async (locale, name) => {
    render({ ...acme, spec: { ...acme.spec, quota: { fileStorage: "1Ti" } }, status: { usage: { fileStorage: "256Gi" } } }, locale);
    expect(await screen.findByRole("progressbar", { name })).toBeTruthy();
  });

  it.each([
    ["en", "Registry storage: 256 GiB / 1 TiB"],
    ["fa", /^فضای رجیستری: ۲۵۶/],
    ["ar", /^تخزين السجل: /],
  ] as const)("shows the registry storage ceiling in bytes (%s)", async (locale, name) => {
    render({ ...acme, spec: { ...acme.spec, quota: { registryStorage: "1Ti" } }, status: { usage: { registryStorage: "256Gi" } } }, locale);
    expect(await screen.findByRole("progressbar", { name })).toBeTruthy();
  });

  it.each([
    ["en", "Storage of volume type fast: 256 GiB / 1 TiB"],
    ["fa", /^فضای ذخیره‌سازی نوع fast: ۲۵۶/],
    ["ar", /^تخزين النوع fast: /],
  ] as const)("shows the ceiling of each volume type (%s)", async (locale, name) => {
    render({ ...acme, spec: { ...acme.spec, quota: { storageByType: { fast: "1Ti" } } }, status: { usage: { storageByType: { fast: "256Gi" } } } }, locale);
    expect(await screen.findByRole("progressbar", { name })).toBeTruthy();
    expect(screen.getAllByRole("progressbar")).toHaveLength(1);
  });

  it("shows an explicit empty state when the tenant has no projects", async () => {
    render(beta);
    expect(await screen.findByText("No projects in this tenant.")).toBeTruthy();
    expect(screen.queryByRole("table", { name: "Projects" })).toBeNull();
    expect(await screen.findByRole("button", { name: "Create project" })).toBeTruthy();
  });

  it("does not imply zero usage before the controller reports it", async () => {
    render({ ...acme, status: {} });
    expect(await screen.findByText("Memory: 256 GiB limit (usage not reported)")).toBeTruthy();
    expect(screen.queryByRole("progressbar")).toBeNull();
  });

  it("TestProjectMembersEditor opens the edit form with the members array", async () => {
    const user = userEvent.setup();
    render();
    await user.click(await screen.findByRole("button", { name: "Edit web" }));
    // The members list and the volume type limits both offer a new item.
    expect(await screen.findAllByRole("button", { name: "Add item" }, { timeout: 15000 })).toHaveLength(2);
    expect(screen.getByRole("button", { name: "Remove item 2" })).toBeTruthy();
    expect(screen.getByText("storageByType")).toBeTruthy();
  });

  it("creates a project with the tenant preset and locked", async () => {
    const user = userEvent.setup();
    render();
    await user.click(await screen.findByRole("button", { name: "Create project" }));
    const tenantRef = await screen.findByLabelText(/^tenantRef/, undefined, { timeout: 15000 });
    expect((tenantRef as HTMLInputElement).value).toBe("acme");
    expect((tenantRef as HTMLInputElement).readOnly).toBe(true);
  });

  it("TestProjectDeleteNeedsTypedName", async () => {
    const user = userEvent.setup();
    const { api } = render();
    await user.click(await screen.findByRole("button", { name: "Delete web" }));
    const dialog = await screen.findByRole("dialog");
    const confirm = within(dialog).getByRole("button", { name: "Delete" }) as HTMLButtonElement;
    expect(confirm.disabled).toBe(true);
    await user.type(within(dialog).getByLabelText("Name"), "web");
    await user.click(confirm);
    await waitFor(() => expect(api.calls.some((call) => call.method === "DELETE")).toBe(true));
  });
});
