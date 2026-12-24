import { useQuery } from "@tanstack/react-query";
import { useLingui } from "@lingui/react/macro";
import { useHttp } from "../api/HttpProvider";
import { kubeClient } from "../api/kube";
import type { ResourceRef } from "../api/kube";
import { Ltr } from "../components/Ltr";
import { formatNumber, formatUnit, parseQuantity } from "../format";
import type { Locale } from "../i18n";
import { valueAt } from "./path";

const volumeTypeRef: ResourceRef = { group: "storage.cloudyfolks.io", version: "v1alpha1", plural: "volumetypes", namespaced: false };

// The limits of a volume type, as the fact that goes next to the type. A
// description list without groups takes the term and its values alone.
export function DiskLimits({ type, grouped = true }: { type: string; grouped?: boolean }) {
  const { t, i18n } = useLingui();
  const locale = i18n.locale as Locale;
  const http = useHttp();
  const query = useQuery({
    queryKey: ["volumetype", type],
    enabled: type !== "",
    retry: false,
    staleTime: 60_000,
    queryFn: () => kubeClient(http).get(volumeTypeRef, undefined, type),
  });
  const object = query.data;
  if (!object) {
    return null;
  }
  const limit = (field: string, text: (value: string) => string) => {
    const value = valueAt(object, `spec.limits.${field}`);
    return typeof value === "number" || typeof value === "string" ? text(String(value)) : undefined;
  };
  const operations = (value: string) => `${formatNumber(Number(value), locale)} IOPS`;
  const rate = (value: string) => {
    const bytes = parseQuantity(value);
    return Number.isNaN(bytes) ? value : formatUnit(bytes, "bytesPerSecond", locale);
  };
  const limits = [
    { unit: "operations", read: limit("readIOPS", operations), write: limit("writeIOPS", operations) },
    { unit: "bytes", read: limit("readBytesPerSecond", rate), write: limit("writeBytesPerSecond", rate) },
  ].filter(({ read, write }) => read !== undefined || write !== undefined);
  if (limits.length === 0) {
    return null;
  }
  const content = (
    <>
      <dt>{t({ id: "diskLimits.title", message: "Disk limits, read / write" })}</dt>
      {/* Two isolated values, so that read stays first in the direction of the title. */}
      {limits.map(({ unit, read, write }) => <dd key={unit}><Ltr>{read ?? "—"}</Ltr> / <Ltr>{write ?? "—"}</Ltr></dd>)}
    </>
  );
  return grouped ? <div>{content}</div> : content;
}
