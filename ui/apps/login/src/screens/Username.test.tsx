import { fireEvent, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import * as api from "../api";
import fixtures from "../fixtures/challenges.json";
import { dirOf, locales } from "../i18n";
import { expectedMessage } from "../test/expectedMessage";
import { renderWithLocale } from "../test/renderWithLocale";
import type { Challenge } from "../types";
import { Username } from "./Username";

vi.mock("../api", async () => {
  const actual = await vi.importActual<typeof import("../api")>("../api");
  return { ...actual, answer: vi.fn(), factor: vi.fn() };
});

const challenge = fixtures.find((f) => f.name === "username")!.challenge as Challenge;

describe("Username", () => {
  beforeEach(() => {
    vi.mocked(api.answer).mockReset();
    vi.mocked(api.answer).mockResolvedValue({ type: "password", csrf: "csrf-2", username: "alice" });
  });

  for (const locale of locales) {
    it(`renders in ${locale} and submits with the CSRF token`, async () => {
      renderWithLocale(<Username challenge={challenge} onChallenge={() => {}} />, locale);
      expect(document.documentElement.dir).toBe(dirOf(locale));
      expect(screen.getByText(expectedMessage(locale, "login.username.title"))).not.toBeNull();
      expect(screen.queryByRole("button", { name: expectedMessage(locale, "login.saxess.start") })).toBeNull();
      fireEvent.change(screen.getByLabelText(expectedMessage(locale, "login.username.label")), { target: { value: "alice" } });
      fireEvent.click(screen.getByText(expectedMessage(locale, "login.username.continue")));
      await waitFor(() => {
        expect(api.answer).toHaveBeenCalledWith({ type: "username", username: "alice" }, challenge.csrf);
      });
    });
  }

  for (const locale of locales) {
    it(`offers the outside methods in ${locale} once there is a username`, async () => {
      vi.mocked(api.factor).mockReset();
      vi.mocked(api.factor).mockResolvedValue({ type: "username", csrf: "csrf-2", error: { code: "factor_unavailable" } });
      const onChallenge = vi.fn();
      const offered: Challenge = { ...challenge, signInMethods: [{ name: "sax", displayName: "sAxess Pro" }] };
      renderWithLocale(<Username challenge={offered} onChallenge={onChallenge} />, locale);
      const button = screen.getByRole("button", { name: expectedMessage(locale, "login.factor.start", { displayName: "sAxess Pro" }) });
      expect(button.hasAttribute("disabled")).toBe(true);
      fireEvent.change(screen.getByLabelText(expectedMessage(locale, "login.username.label")), { target: { value: "alice" } });
      fireEvent.click(button);
      await waitFor(() => {
        expect(api.factor).toHaveBeenCalledWith({ type: "factor-start", method: "sax", username: "alice" }, challenge.csrf);
      });
      await waitFor(() => expect(onChallenge).toHaveBeenCalled());
      expect(api.answer).not.toHaveBeenCalled();
    });
  }

  for (const locale of locales) {
    it(`blocks every way on in ${locale} while a start is in flight`, async () => {
      let answer: (next: Challenge) => void = () => {};
      vi.mocked(api.factor).mockReset();
      vi.mocked(api.factor).mockReturnValue(new Promise<Challenge>((resolve) => (answer = resolve)));
      const offered: Challenge = {
        ...challenge,
        saxess: true,
        signInMethods: [{ name: "sax", displayName: "Phone" }],
        providers: [{ name: "dex", displayName: "Dadehat SSO", type: "oidc" }],
      };
      renderWithLocale(<Username challenge={offered} onChallenge={() => {}} />, locale);
      const field = screen.getByLabelText(expectedMessage(locale, "login.username.label"));
      fireEvent.change(field, { target: { value: "alice" } });
      fireEvent.click(screen.getByRole("button", { name: expectedMessage(locale, "login.factor.start", { displayName: "Phone" }) }));
      await screen.findByText(expectedMessage(locale, "login.factor.starting"));
      for (const button of screen.getAllByRole("button")) {
        if (button.closest("form") || button.textContent === "Dadehat SSO") {
          expect(button.hasAttribute("disabled")).toBe(true);
        }
      }
      fireEvent.submit(field.closest("form")!);
      expect(api.answer).not.toHaveBeenCalled();
      answer({ type: "username", csrf: "csrf-2", error: { code: "factor_unavailable" } });
      await waitFor(() => expect(screen.queryByText(expectedMessage(locale, "login.factor.starting"))).toBeNull());
      expect(screen.getByRole("button", { name: expectedMessage(locale, "login.username.continue") }).hasAttribute("disabled")).toBe(false);
    });
  }

  it("drops the message of a failed request once a later one is answered", async () => {
    vi.mocked(api.answer).mockReset();
    vi.mocked(api.answer).mockRejectedValueOnce(new api.ApiError("csrf"));
    vi.mocked(api.answer).mockResolvedValueOnce({ type: "username", csrf: "csrf-2" });
    renderWithLocale(<Username challenge={challenge} onChallenge={() => {}} />, "en");
    const next = screen.getByText(expectedMessage("en", "login.username.continue"));
    fireEvent.click(next);
    await screen.findByRole("alert");
    fireEvent.click(next);
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
  });

  it("offers the providers listed on the username challenge", async () => {
    const withProviders: Challenge = { ...challenge, providers: [{ name: "dex", displayName: "Dadehat SSO", type: "oidc" }] };
    renderWithLocale(<Username challenge={withProviders} onChallenge={() => {}} />, "en");
    fireEvent.click(screen.getByText("Dadehat SSO"));
    await waitFor(() => {
      expect(api.answer).toHaveBeenCalledWith({ type: "providers", provider: "dex" }, challenge.csrf);
    });
  });
});
