import { fireEvent, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import * as api from "../api";
import { dirOf, locales } from "../i18n";
import { expectedMessage } from "../test/expectedMessage";
import { renderWithLocale } from "../test/renderWithLocale";
import { FactorsSection } from "./FactorsSection";

const { MockApiError } = vi.hoisted(() => {
  class MockApiError extends Error {
    code: string;
    constructor(code: string) {
      super(code);
      this.code = code;
    }
  }
  return { MockApiError };
});

vi.mock("../api", () => ({ addFactor: vi.fn(), confirmFactor: vi.fn(), removeFactor: vi.fn(), ApiError: MockApiError }));
vi.mock("../qr", () => ({ otpauthSVG: vi.fn().mockResolvedValue("<svg data-testid='qr'></svg>") }));

const phone = { name: "phone", displayName: "Phone approval", enrolled: false, pending: false };
const added = {
  display: { text: "Scan <b>this</b>", values: [{ label: "Token", value: "abc123" }], qr: "addon:abc" },
  expiresAt: "2026-01-01T00:00:00Z",
};

function show(locale: (typeof locales)[number], factor = phone, proof: "totp" | "password" | "session" = "password") {
  renderWithLocale(
    <FactorsSection csrf="csrf-acct" factors={[factor]} proof={proof} onChanged={() => {}} onSessionExpired={() => {}} />,
    locale,
  );
}

const click = (locale: (typeof locales)[number], id: string) => fireEvent.click(screen.getByText(expectedMessage(locale, id)));

describe("FactorsSection", () => {
  beforeEach(() => {
    vi.mocked(api.addFactor).mockReset().mockResolvedValue(added);
    vi.mocked(api.confirmFactor).mockReset();
    vi.mocked(api.removeFactor).mockReset().mockResolvedValue(undefined);
  });

  for (const locale of locales) {
    it(`adds and confirms a method in ${locale}`, async () => {
      vi.mocked(api.confirmFactor)
        .mockResolvedValueOnce({ state: "pending" })
        .mockResolvedValueOnce({ state: "ready", recoveryCodes: ["aaaaa-bbbbb"] });
      show(locale);
      expect(document.documentElement.dir).toBe(dirOf(locale));
      click(locale, "account.factor.add");
      expect(api.addFactor).not.toHaveBeenCalled();
      fireEvent.change(screen.getByLabelText(expectedMessage(locale, "account.factor.password")), {
        target: { value: "secret words" },
      });
      click(locale, "account.factor.continue");
      expect(await screen.findByText("abc123")).not.toBeNull();
      expect(api.addFactor).toHaveBeenCalledWith("phone", { password: "secret words" }, "csrf-acct");
      expect(screen.getByText("Scan <b>this</b>")).not.toBeNull();
      expect(screen.getByText(expectedMessage(locale, "account.factor.message", { displayName: "Phone approval" }))).not.toBeNull();
      expect(await screen.findByTestId("qr")).not.toBeNull();

      click(locale, "account.factor.confirm");
      expect(await screen.findByText(expectedMessage(locale, "account.factor.notApproved"))).not.toBeNull();
      click(locale, "account.factor.confirm");
      expect(await screen.findByText("aaaaa-bbbbb")).not.toBeNull();
      expect(screen.queryByText("abc123")).toBeNull();
    });

    it(`says in ${locale} why the last method stays`, async () => {
      vi.mocked(api.removeFactor).mockRejectedValue(new MockApiError("second_factor_required"));
      show(locale, { ...phone, enrolled: true }, "session");
      click(locale, "account.factor.remove");
      expect(await screen.findByRole("alert")).toHaveProperty(
        "textContent",
        expectedMessage(locale, "account.factor.error.second_factor_required"),
      );
      expect(api.removeFactor).toHaveBeenCalledWith("phone", {}, "csrf-acct");
    });
  }

  it("asks for a TOTP code once TOTP is set up", async () => {
    show("en", { ...phone, pending: true }, "totp");
    click("en", "account.factor.remove");
    expect(screen.getByText(expectedMessage("en", "account.factor.code"))).not.toBeNull();
    const submit = () => screen.getByText(expectedMessage("en", "account.factor.continue")).closest("button")!;
    expect(submit().disabled).toBe(true);
    fireEvent.click(submit());
    expect(api.removeFactor).not.toHaveBeenCalled();
  });
});
