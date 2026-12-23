import { fireEvent, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import * as api from "../api";
import fixtures from "../fixtures/challenges.json";
import { dirOf, locales } from "../i18n";
import { expectedMessage } from "../test/expectedMessage";
import { renderWithLocale } from "../test/renderWithLocale";
import type { Challenge } from "../types";
import { Factor } from "./Factor";

vi.mock("../api", async () => {
  const actual = await vi.importActual<typeof import("../api")>("../api");
  return { ...actual, factor: vi.fn(), answer: vi.fn() };
});

const challenge = fixtures.find((f) => f.name === "factor")!.challenge as Challenge;
const name = { displayName: "sAxess Pro" };
const choice = fixtures.find((f) => f.name === "second-factor")!.challenge as Challenge;
const { factors: _factors, ...none } = choice;
const { methods: _methods, ...bare } = none;

describe("Factor", () => {
  beforeEach(() => {
    vi.mocked(api.factor).mockReset();
    vi.mocked(api.answer).mockReset();
  });

  for (const locale of locales) {
    it(`shows the match code in ${locale} and checks for the approval`, async () => {
      vi.mocked(api.factor).mockResolvedValueOnce(challenge);
      renderWithLocale(<Factor challenge={challenge} onChallenge={() => {}} />, locale);
      expect(document.documentElement.dir).toBe(dirOf(locale));
      expect(screen.getByRole("heading").textContent).toBe(expectedMessage(locale, "login.factor.title", name));
      expect(screen.getByText("4271").getAttribute("dir")).toBe("ltr");
      fireEvent.click(screen.getByText(expectedMessage(locale, "login.factor.check")));
      await waitFor(() => {
        expect(api.factor).toHaveBeenCalledWith({ type: "factor" }, challenge.csrf);
      });
      await screen.findByText(expectedMessage(locale, "login.factor.pending"));
      expect(api.answer).not.toHaveBeenCalled();
    });

    it(`says in ${locale} that the add-on is not available and keeps the wait`, async () => {
      const unavailable: Challenge = { ...challenge, error: { code: "factor_unavailable" } };
      renderWithLocale(<Factor challenge={unavailable} onChallenge={() => {}} />, locale);
      expect(screen.getByRole("alert").textContent).toBe(expectedMessage(locale, "login.error.factor_unavailable"));
      expect(screen.getByText("4271")).not.toBeNull();
    });
  }

  for (const locale of locales) {
    it(`leaves the wait for another method in ${locale}`, async () => {
      const next: Challenge = { type: "username", csrf: "csrf-2" };
      const onChallenge = vi.fn();
      vi.mocked(api.factor).mockResolvedValueOnce(next);
      const unavailable: Challenge = { ...challenge, error: { code: "factor_unavailable" } };
      renderWithLocale(<Factor challenge={unavailable} onChallenge={onChallenge} />, locale);
      fireEvent.click(screen.getByRole("button", { name: expectedMessage(locale, "login.factor.other") }));
      await waitFor(() => expect(onChallenge).toHaveBeenCalledWith(next));
      expect(api.factor).toHaveBeenCalledWith({ type: "factor-cancel" }, challenge.csrf);
    });
  }

  it("hands the next step to onChallenge", async () => {
    const onChallenge = vi.fn();
    const denied: Challenge = { type: "error", error: { code: "denied" } };
    vi.mocked(api.factor).mockResolvedValueOnce(denied);
    renderWithLocale(<Factor challenge={challenge} onChallenge={onChallenge} />, "en");
    fireEvent.click(screen.getByText(expectedMessage("en", "login.factor.check")));
    await waitFor(() => expect(onChallenge).toHaveBeenCalledWith(denied));
  });

  it("shows a rejected check", async () => {
    vi.mocked(api.factor).mockRejectedValueOnce(new api.ApiError("rate_limited"));
    renderWithLocale(<Factor challenge={challenge} onChallenge={() => {}} />, "en");
    fireEvent.click(screen.getByText(expectedMessage("en", "login.factor.check")));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe(expectedMessage("en", "login.error.rate_limited"));
  });

  for (const locale of locales) {
    it(`offers the second factors in ${locale} and starts one`, async () => {
      vi.mocked(api.factor).mockResolvedValueOnce(challenge);
      const onChallenge = vi.fn();
      renderWithLocale(<Factor challenge={choice} onChallenge={onChallenge} />, locale);
      expect(screen.getByRole("heading").textContent).toBe(expectedMessage(locale, "login.secondFactor.title"));
      fireEvent.click(screen.getByRole("button", { name: expectedMessage(locale, "login.secondFactor.use", name) }));
      await waitFor(() => expect(onChallenge).toHaveBeenCalledWith(challenge));
      expect(api.factor).toHaveBeenCalledWith({ type: "factor-start", method: "sax" }, choice.csrf);
    });

    it(`says in ${locale} that no second factor is available and takes a recovery code`, () => {
      const onChallenge = vi.fn();
      renderWithLocale(<Factor challenge={none} onChallenge={onChallenge} />, locale);
      expect(screen.getByText(expectedMessage(locale, "login.secondFactor.none"))).not.toBeNull();
      fireEvent.click(screen.getByRole("button", { name: expectedMessage(locale, "login.totp.useRecovery") }));
      expect(onChallenge).toHaveBeenCalledWith({ ...none, type: "recovery" });
      expect(api.factor).not.toHaveBeenCalled();
    });
  }

  it("offers no recovery code to a user without codes", () => {
    renderWithLocale(<Factor challenge={bare} onChallenge={() => {}} />, "en");
    expect(screen.getByText(expectedMessage("en", "login.secondFactor.noneNoRecovery"))).not.toBeNull();
    expect(screen.queryByRole("button")).toBeNull();
  });
});
