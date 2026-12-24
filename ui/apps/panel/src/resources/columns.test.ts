import { createElement } from "react";
import { screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import type { KubeObject } from "../api/types";
import { renderPanel } from "../test/renderPanel";
import { columnsByPlural, type ColumnContext } from "./columns";
import { detailFacts } from "./detailFacts";

const context: ColumnContext = { locale: "en", now: new Date(), detailPath: () => undefined };

const elasticIp = (spec: Record<string, unknown>, status: Record<string, unknown>): KubeObject =>
  ({ apiVersion: "network.cloudyfolks.io/v1alpha1", kind: "ElasticIP", metadata: { name: "ip1", namespace: "acme-web" }, spec, status }) as KubeObject;

describe("elastic IP columns", () => {
  const column = columnsByPlural.elasticips?.find((def) => def.id === "providerNetwork");

  it("shows the pool that the operator chose", () => {
    expect(column?.sortValue?.(elasticIp({}, { providerNetwork: "pool-b" }))).toBe("pool-b");
  });

  it("shows the named pool before the operator has written the status", () => {
    expect(column?.sortValue?.(elasticIp({ providerNetwork: "external" }, {}))).toBe("external");
  });
});

const container = (status: Record<string, unknown>): KubeObject =>
  ({ apiVersion: "compute.cloudyfolks.io/v1alpha1", kind: "Container", metadata: { name: "web", namespace: "acme-web" }, spec: { image: "registry.example.test/web:1" }, status }) as KubeObject;

const build = (spec: Record<string, unknown>, status: Record<string, unknown>): KubeObject =>
  ({ apiVersion: "compute.cloudyfolks.io/v1alpha1", kind: "Build", metadata: { name: "shop", namespace: "acme-web" }, spec, status }) as KubeObject;

describe("build columns", () => {
  const columns = columnsByPlural.builds ?? [];

  it("sorts the phase and the type", () => {
    expect(columns.find((def) => def.id === "phase")?.sortValue?.(build({}, { phase: "Succeeded" }))).toBe("Succeeded");
    expect(columns.find((def) => def.id === "type")?.sortValue?.(build({ type: "buildpacks" }, {}))).toBe("buildpacks");
    expect(columns.find((def) => def.id === "type")?.sortValue?.(build({}, {}))).toBe("");
  });

  it("shows the output image", () => {
    const image = columns.find((def) => def.id === "image");
    expect(image?.sortValue?.(build({ output: { image: "registry.example.test/acme/shop:1" } }, {}))).toBe("registry.example.test/acme/shop:1");
  });
});

const kubernetesCluster = (spec: Record<string, unknown>, status: Record<string, unknown>): KubeObject =>
  ({ apiVersion: "compute.cloudyfolks.io/v1alpha1", kind: "KubernetesCluster", metadata: { name: "prod", namespace: "acme-web" }, spec, status }) as KubeObject;

describe("kubernetes cluster columns", () => {
  const columns = columnsByPlural.kubernetesclusters ?? [];

  it("sorts the workers by the running count", () => {
    const workers = columns.find((def) => def.id === "workers");
    const spec = { workers: [{ name: "a" }, { name: "b" }, { name: "c" }] };
    expect(workers?.sortValue?.(kubernetesCluster(spec, { workers: [{ name: "a", phase: "Running" }, { name: "b", phase: "Starting" }, { name: "c", phase: "Running" }] }))).toBe(2);
    expect(workers?.sortValue?.(kubernetesCluster(spec, {}))).toBe(0);
  });

  it("sorts by version and endpoint", () => {
    const object = kubernetesCluster({ version: "v1.36.3+k0s.1" }, { endpoint: "https://10.100.0.10:6443" });
    expect(columns.find((def) => def.id === "version")?.sortValue?.(object)).toBe("v1.36.3+k0s.1");
    expect(columns.find((def) => def.id === "endpoint")?.sortValue?.(object)).toBe("https://10.100.0.10:6443");
  });
});

describe("container columns", () => {
  const columns = columnsByPlural.containers ?? [];

  it("sorts the replicas by the ready count", () => {
    const replicas = columns.find((def) => def.id === "replicas");
    expect(replicas?.sortValue?.(container({ replicas: 3, readyReplicas: 2 }))).toBe(2);
    expect(replicas?.sortValue?.(container({}))).toBe(0);
  });

  it("sorts the addresses by the first pod address", () => {
    const addresses = columns.find((def) => def.id === "addresses");
    expect(addresses?.sortValue?.(container({ addresses: ["10.0.0.4", "10.0.0.5"] }))).toBe("10.0.0.4");
    expect(addresses?.sortValue?.(container({}))).toBe("");
  });

  it("shows the image", () => {
    const image = columns.find((def) => def.id === "image");
    expect(image?.sortValue?.(container({}))).toBe("registry.example.test/web:1");
  });
});

const database = (spec: Record<string, unknown>, status: Record<string, unknown>): KubeObject =>
  ({ apiVersion: "database.cloudyfolks.io/v1alpha1", kind: "Database", metadata: { name: "orders", namespace: "acme-web" }, spec, status }) as KubeObject;

describe("database columns", () => {
  const columns = columnsByPlural.databases ?? [];

  it("sorts by the phase and the first proxy address", () => {
    expect(columns.find((def) => def.id === "phase")?.sortValue?.(database({}, { phase: "Ready" }))).toBe("Ready");
    const addresses = columns.find((def) => def.id === "addresses");
    expect(addresses?.sortValue?.(database({}, { addresses: [{ subnet: "default", ip: "10.100.0.20", port: 5432 }] }))).toBe("10.100.0.20");
    expect(addresses?.sortValue?.(database({}, {}))).toBe("");
  });

  it("shows the engine, the version and the class", () => {
    const spec = { engine: "postgresql", version: "17", class: "small" };
    for (const [id, want] of [["engine", "postgresql"], ["version", "17"], ["class", "small"]] as const) {
      expect(columns.find((def) => def.id === id)?.sortValue?.(database(spec, {}))).toBe(want);
    }
  });
});

describe("database access columns", () => {
  const user = (spec: Record<string, unknown>, status: Record<string, unknown>): KubeObject =>
    ({ apiVersion: "database.cloudyfolks.io/v1alpha1", kind: "DatabaseUser", metadata: { name: "alice", namespace: "acme-web" }, spec, status }) as KubeObject;

  it("counts the grants of a user", () => {
    const grants = columnsByPlural.databaseusers?.find((def) => def.id === "grants");
    expect(grants?.sortValue?.(user({ grants: [{ database: "app", level: "all" }, { database: "shop", level: "readonly" }] }, {}))).toBe(2);
    expect(grants?.sortValue?.(user({}, {}))).toBe(0);
  });

  it("shows the real database name of a schema", () => {
    const schema = { apiVersion: "database.cloudyfolks.io/v1alpha1", kind: "DatabaseSchema", metadata: { name: "scratch", namespace: "acme-web" }, spec: {}, status: { name: "scratch_data" } } as KubeObject;
    expect(columnsByPlural.databaseschemas?.find((def) => def.id === "databaseName")?.sortValue?.(schema)).toBe("scratch_data");
  });
});

describe("database image column", () => {
  it("shows a short digest but keeps the full reference for the tooltip and sorting", () => {
    const column = columnsByPlural.databaseversions?.find((def) => def.id === "image");
    const image = `registry.test/postgres:17@sha256:${"a".repeat(64)}`;
    const object = database({ image }, {});
    renderPanel(createElement("div", undefined, column?.render(object, context)));
    expect(screen.getByTitle(image).textContent).toBe("registry.test/postgres:17@sha256:aaaaaaaaaaaa…");
    expect(column?.sortValue?.(object)).toBe(image);
    expect(object.spec?.image).toBe(image);
  });
});

describe("registry quota column", () => {
  it("shows a registry without a quota as unlimited", () => {
    const column = columnsByPlural.registries?.find((def) => def.id === "quota");
    const registry = { kind: "Registry", metadata: { name: "test" } };
    renderPanel(createElement("div", undefined,
      createElement("span", undefined, column?.render(registry, context)),
      createElement("span", undefined, column?.render({ ...registry, spec: { quotaGB: 10 } }, context)),
    ));
    expect(screen.getByText("Unlimited")).toBeTruthy();
    expect(screen.getByText("10 GiB")).toBeTruthy();
  });
});

describe("registry contents", () => {
  const registry = {
    apiVersion: "registry.cloudyfolks.io/v1alpha1", kind: "Registry", metadata: { name: "images", namespace: "acme-web" },
    status: { tagCount: 3, untaggedCount: 1, lastScanTime: "2026-10-01T10:00:00Z", repositories: [
      { name: "app", tagCount: 2, tags: [{ name: "v2" }, { name: "v1" }] },
      { name: "base", tagCount: 0 },
    ] },
  } as unknown as KubeObject;

  it("names the repositories with their newest tags on the detail page", () => {
    const facts = detailFacts("registries", registry, "en").map((fact) => [fact.label.id, fact.values.map((entry) => entry.value)]);
    expect(facts).toContainEqual(["col.tags", [3]]);
    expect(facts).toContainEqual(["detail.field.untagged", [1]]);
    expect(facts).toContainEqual(["detail.field.newestTags", ["app: v2, v1", "base"]]);
    expect(facts.find(([id]) => id === "detail.field.lastScan")?.[1]).toHaveLength(1);
    expect(facts.find(([id]) => id === "detail.field.untaggedImages")?.[1]).toEqual([]);
  });

  it("shows the retention rules, what goes next and what went last", () => {
    const retained = {
      ...registry,
      spec: { retention: { keepLastN: 5, tagPattern: "dev-*" } },
      status: {
        nextRetention: { previewed: true, time: "2026-10-02T10:00:00Z", tags: 1, manifests: 0, remove: ["app:dev-1"] },
        lastRetention: { time: "2026-10-01T10:00:00Z", removedTags: 2, removedManifests: 1, removed: ["app:dev-0"] },
      },
    } as unknown as KubeObject;
    const facts = detailFacts("registries", retained, "en").map((fact) => [fact.label.id, fact.values.map((entry) => (typeof entry.value === "object" ? entry.value.id : entry.value))]);
    expect(facts).toContainEqual(["detail.field.keepLastN", [5]]);
    expect(facts).toContainEqual(["detail.field.retainDays", []]);
    expect(facts).toContainEqual(["detail.field.tagPattern", ["dev-*"]]);
    expect(facts).toContainEqual(["detail.field.untaggedImages", ["retention.untagged.removed"]]);
    expect(facts).toContainEqual(["col.schedule", ["retention.schedule.daily"]]);
    expect(facts).toContainEqual(["detail.field.toBeRemovedCount", [1]]);
    expect(facts).toContainEqual(["detail.field.toBeRemoved", ["app:dev-1"]]);
    expect(facts).toContainEqual(["detail.field.removedCount", [3]]);
    expect(facts).toContainEqual(["detail.field.removed", ["app:dev-0"]]);
  });

  it("shows no removal and no count while nothing is removed or previewed", () => {
    const facts = (retention: object, status: object) =>
      new Map(detailFacts("registries", { ...registry, spec: { retention }, status } as unknown as KubeObject, "en").map((fact) => [fact.label.id, fact.values.length]));
    const idle = facts({}, { nextRetention: { tags: 0, manifests: 0 } });
    expect(idle.get("detail.field.untaggedImages")).toBe(0);
    expect(idle.get("col.schedule")).toBe(0);
    expect(idle.get("detail.field.toBeRemovedCount")).toBe(0);
    const invalid = facts({ keepLastN: 1, tagPattern: "[" }, { conditions: [{ type: "RetentionReady", status: "False", reason: "InvalidTagPattern" }] });
    expect(invalid.get("detail.field.untaggedImages")).toBe(0);
    expect(invalid.get("col.schedule")).toBe(0);
  });
});
