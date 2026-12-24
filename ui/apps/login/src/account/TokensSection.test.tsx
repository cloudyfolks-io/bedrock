import { fireEvent, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import * as api from "../api";
import { dirOf, locales } from "../i18n";
import { expectedMessage } from "../test/expectedMessage";
import { renderWithLocale } from "../test/renderWithLocale";
import { TokensSection } from "./TokensSection";

vi.mock("../api", () => ({
  listTokens: vi.fn(),
  createToken: vi.fn(),
  listGrants: vi.fn(),
  revokeToken: vi.fn(),
  ApiError: class ApiError extends Error {
    code: string;
    constructor(code: string) {
      super(code);
      this.code = code;
    }
  },
}));

describe("TokensSection", () => {
  beforeEach(() => {
    vi.mocked(api.listTokens).mockReset();
    vi.mocked(api.listTokens).mockResolvedValue([]);
    vi.mocked(api.listGrants).mockReset();
    vi.mocked(api.listGrants).mockResolvedValue({ projects: [] });
    vi.mocked(api.createToken).mockReset();
    vi.mocked(api.createToken).mockResolvedValue({ id: "tok-1", token: "brk_secretvalue" });
  });

  for (const locale of locales) {
    it(`creates a token in ${locale}, shows it once with the CSRF token`, async () => {
      renderWithLocale(<TokensSection csrf="csrf-acct" onSessionExpired={() => {}} />, locale);
      expect(document.documentElement.dir).toBe(dirOf(locale));
      fireEvent.change(screen.getByLabelText(expectedMessage(locale, "account.tokens.descriptionLabel")), { target: { value: "laptop" } });
      fireEvent.click(screen.getByText(expectedMessage(locale, "account.tokens.create")));
      await waitFor(() => {
        expect(api.createToken).toHaveBeenCalledWith("laptop", undefined, null, "csrf-acct");
      });
      expect(await screen.findByText("brk_secretvalue")).not.toBeNull();
    });
  }

  const choose = async (label: string, option: string) => {
    fireEvent.click(screen.getByRole("combobox", { name: label }));
    const chosen = await screen.findByRole("option", { name: option });
    // The list takes a click only after the pointer went down on the option.
    fireEvent.pointerDown(chosen, { pointerType: "mouse" });
    fireEvent.click(chosen);
    await waitFor(() => expect(screen.queryByRole("listbox")).toBeNull());
  };

  for (const locale of locales) {
    it(`creates a token for one project and role in ${locale}`, async () => {
      vi.mocked(api.listGrants).mockResolvedValue({
        projects: [{ name: "web", displayName: "Web shop", roles: ["editor", "viewer"] }],
      });
      renderWithLocale(<TokensSection csrf="csrf-acct" onSessionExpired={() => {}} />, locale);
      const message = (id: string) => expectedMessage(locale, id);
      await screen.findByRole("combobox", { name: message("account.tokens.accessLabel") });
      await choose(message("account.tokens.accessLabel"), message("account.tokens.access.limited"));
      const create = screen.getByText(message("account.tokens.create")).closest("button")!;
      // A row that is not filled in must not give a token with every right.
      expect(create.disabled).toBe(true);
      await choose(message("account.tokens.projectLabel"), "Web shop (web)");
      await choose(message("account.tokens.roleLabel"), message("account.tokens.role.viewer"));
      fireEvent.click(create);
      await waitFor(() => {
        expect(api.createToken).toHaveBeenCalledWith("", [{ project: "web", role: "viewer" }], null, "csrf-acct");
      });
    });
  }

  it("shows the grants of a token", async () => {
    vi.mocked(api.listTokens).mockResolvedValue([
      { id: "a", description: "ci", grants: [{ project: "web", role: "acme-operator" }], expiresAt: null, lastUsed: null },
    ]);
    renderWithLocale(<TokensSection csrf="csrf-acct" onSessionExpired={() => {}} />, "en");
    expect(await screen.findByText("web")).not.toBeNull();
    expect(screen.getByText("acme-operator")).not.toBeNull();
  });

  it("sends the user to login when creating a token answers no_session", async () => {
    vi.mocked(api.createToken).mockRejectedValue(new api.ApiError("no_session"));
    const onSessionExpired = vi.fn();
    renderWithLocale(<TokensSection csrf="csrf-acct" onSessionExpired={onSessionExpired} />, "en");
    fireEvent.change(screen.getByLabelText(expectedMessage("en", "account.tokens.descriptionLabel")), { target: { value: "laptop" } });
    fireEvent.click(screen.getByText(expectedMessage("en", "account.tokens.create")));
    await waitFor(() => {
      expect(onSessionExpired).toHaveBeenCalledTimes(1);
    });
  });

  it("shows an error instead of an empty list when loading tokens fails", async () => {
    vi.mocked(api.listTokens).mockRejectedValue(new Error("network down"));
    renderWithLocale(<TokensSection csrf="csrf-acct" onSessionExpired={() => {}} />, "en");
    expect(await screen.findByRole("alert")).not.toBeNull();
  });
});
