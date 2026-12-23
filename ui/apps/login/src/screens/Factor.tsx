import { useState } from "react";
import { useLingui } from "@lingui/react/macro";
import { Alert, Button, Card } from "@bedrock/design";
import * as api from "../api";
import type { Answer } from "../types";
import { errorDescriptor } from "../errorMessages";
import { codeFromRejection, useFocusOnError } from "../useAnswer";
import type { ScreenProps } from "../screens";
import { asRecovery, SecondFactorButtons } from "./SecondFactorButtons";

export function Factor({ challenge, onChallenge }: ScreenProps) {
  const { t } = useLingui();
  const [busy, setBusy] = useState(false);
  const [notApproved, setNotApproved] = useState(false);
  const [rejection, setRejection] = useState<string | null>(null);
  const error = rejection ?? challenge.error?.code ?? null;
  const errorRef = useFocusOnError(error !== null);
  const displayName = challenge.factor?.displayName ?? "";

  async function send(answer: Answer) {
    setBusy(true);
    setNotApproved(false);
    setRejection(null);
    try {
      const next = await api.factor(answer, challenge.csrf ?? "");
      setNotApproved(answer.type === "factor" && next.type === "factor" && !next.error);
      onChallenge(next);
    } catch (reason) {
      setRejection(codeFromRejection(reason));
    } finally {
      setBusy(false);
    }
  }

  const errorAlert = error ? (
    <div ref={errorRef}>
      <Alert tone="error">{t(errorDescriptor(error))}</Alert>
    </div>
  ) : null;

  // The second factor step before a wait.
  if (!challenge.factor) {
    const recovery = challenge.methods?.includes("recovery") ?? false;
    return (
      <Card title={t({ id: "login.secondFactor.title", message: "Confirm with a second factor" })}>
        {errorAlert}
        {challenge.factors?.length ? null : (
          <p>
            {recovery
              ? t({ id: "login.secondFactor.none", message: "No second factor is available now. Use a recovery code or ask your administrator." })
              : t({ id: "login.secondFactor.noneNoRecovery", message: "No second factor is available now. Ask your administrator." })}
          </p>
        )}
        <SecondFactorButtons factors={challenge.factors} disabled={busy} onStart={(method) => send({ type: "factor-start", method })} />
        {recovery ? (
          <Button variant="secondary" onClick={() => onChallenge(asRecovery(challenge))}>
            {t({ id: "login.totp.useRecovery", message: "Use a recovery code instead" })}
          </Button>
        ) : null}
      </Card>
    );
  }

  return (
    <Card title={t({ id: "login.factor.title", message: `Approve sign-in with ${displayName}` })}>
      {errorAlert}
      <p>{t({ id: "login.factor.instructions", message: "Approve this sign-in on your device. Then return here and select Check approval." })}</p>
      <p>{t({ id: "login.factor.code", message: "Approve only if your device shows this code:" })}</p>
      <p>
        <code className="match-code" dir="ltr">{challenge.factor?.code}</code>
      </p>
      <p role="status">
        {notApproved ? t({ id: "login.factor.pending", message: "No approval found. You can check again after approving the request." }) : null}
      </p>
      <Button variant="primary" disabled={busy} onClick={() => send({ type: "factor" })}>
        {t({ id: "login.factor.check", message: "Check approval" })}
      </Button>
      <Button variant="secondary" disabled={busy} onClick={() => send({ type: "factor-cancel" })}>
        {t({ id: "login.factor.other", message: "Use another way to sign in" })}
      </Button>
      <p>{t({ id: "login.factor.restart", message: "If the request expired or was denied, return to the app where you started sign-in and try again." })}</p>
    </Card>
  );
}
