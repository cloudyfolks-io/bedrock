import { screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import fixtures from "../fixtures/challenges.json";
import { dirOf, locales } from "../i18n";
import { expectedMessage } from "../test/expectedMessage";
import { renderWithLocale } from "../test/renderWithLocale";
import type { Challenge } from "../types";
import { ErrorScreen } from "./ErrorScreen";

const challenge = fixtures.find((f) => f.name === "error")!.challenge as Challenge;

describe("ErrorScreen", () => {
  for (const locale of locales) {
    it(`renders the mapped message in ${locale}, never the server code`, () => {
      renderWithLocale(<ErrorScreen challenge={challenge} onChallenge={() => {}} />, locale);
      expect(document.documentElement.dir).toBe(dirOf(locale));
      expect(screen.getByRole("alert").textContent).toBe(expectedMessage(locale, "login.error.invalid_credentials"));
      expect(screen.queryByText("invalid_credentials")).toBeNull();
    });

    it(`says in ${locale} that the method no longer works for this sign-in`, () => {
      renderWithLocale(<ErrorScreen challenge={{ type: "error", error: { code: "method_revoked" } }} onChallenge={() => {}} />, locale);
      expect(screen.getByRole("alert").textContent).toBe(expectedMessage(locale, "login.error.method_revoked"));
    });
  }

  it("says after a denial where to start again, because Try again reads the same ended request", () => {
    renderWithLocale(<ErrorScreen challenge={{ type: "error", error: { code: "denied" } }} onChallenge={() => {}} />, "en");
    expect(screen.getByRole("alert").textContent).toContain("Start it again from the application.");
  });
});
