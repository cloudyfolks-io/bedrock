import { useEffect, useState } from "react";
import { useLingui } from "@lingui/react/macro";
import { Alert, Button, OtpField, TextField } from "@bedrock/design";
import * as api from "../api";
import { factorErrorDescriptor } from "../errorMessages";
import { otpauthSVG } from "../qr";
import type { AccountFactor, AddedFactor, Proof, ProofKind } from "../types";
import { handleAccountError } from "./session";

interface FactorsSectionProps {
  csrf: string;
  factors: AccountFactor[];
  proof: ProofKind;
  onChanged: () => void;
  onSessionExpired: () => void;
}

export function FactorsSection({ factors, ...props }: FactorsSectionProps) {
  return (
    <>
      {factors.map((factor) => (
        <Factor key={factor.name} factor={factor} {...props} />
      ))}
    </>
  );
}

type Action = "add" | "remove";

function Factor({ factor, csrf, proof, onChanged, onSessionExpired }: Omit<FactorsSectionProps, "factors"> & { factor: AccountFactor }) {
  const { t } = useLingui();
  const [asking, setAsking] = useState<Action | null>(null);
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const [added, setAdded] = useState<AddedFactor | null>(null);
  const [recoveryCodes, setRecoveryCodes] = useState<string[] | null>(null);
  const [notApproved, setNotApproved] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const displayName = factor.displayName;

  const fail = (thrown: unknown) => handleAccountError(thrown, onSessionExpired, setError);

  const run = (action: Action, given: Proof) => {
    setError(null);
    setNotApproved(false);
    const done = () => {
      setAsking(null);
      setPassword("");
      setCode("");
      onChanged();
    };
    if (action === "add") {
      api
        .addFactor(factor.name, given, csrf)
        .then((result) => {
          setAdded(result);
          done();
        })
        .catch(fail);
    } else {
      api
        .removeFactor(factor.name, given, csrf)
        .then(() => {
          setAdded(null);
          done();
        })
        .catch(fail);
    }
  };

  // A recent sign-in is the proof, so there is nothing to ask for.
  const start = (action: Action) => (proof === "session" ? run(action, {}) : setAsking(action));

  const confirm = () => {
    setError(null);
    setNotApproved(false);
    api
      .confirmFactor(factor.name, csrf)
      .then((result) => {
        if (result.state !== "ready") {
          setNotApproved(true);
          return;
        }
        setAdded(null);
        setRecoveryCodes(result.recoveryCodes ?? null);
        onChanged();
      })
      .catch(fail);
  };

  if (recoveryCodes) {
    return (
      <section>
        <h3>{displayName}</h3>
        <p>{t({ id: "account.recovery.hint", message: "Each code works once. Store them somewhere safe." })}</p>
        <ul>
          {recoveryCodes.map((recoveryCode) => (
            <li key={recoveryCode}>{recoveryCode}</li>
          ))}
        </ul>
        <Button variant="secondary" onClick={() => navigator.clipboard.writeText(recoveryCodes.join("\n"))}>
          {t({ id: "account.recovery.copy", message: "Copy" })}
        </Button>
        <Button variant="primary" onClick={() => setRecoveryCodes(null)}>
          {t({ id: "account.done", message: "Done" })}
        </Button>
      </section>
    );
  }

  return (
    <section>
      <h3>{displayName}</h3>
      <p>
        {factor.enrolled
          ? t({ id: "account.factor.enrolled", message: "Enabled" })
          : factor.pending
            ? t({ id: "account.factor.pending", message: "Waiting for confirmation" })
            : t({ id: "account.factor.notEnrolled", message: "Not set up" })}
      </p>
      {error ? <Alert tone="error">{t(factorErrorDescriptor(error))}</Alert> : null}
      {notApproved ? (
        <Alert tone="info">{t({ id: "account.factor.notApproved", message: "No device is approved yet. Try again after the approval." })}</Alert>
      ) : null}
      {added ? <AddOnMessage displayName={displayName} added={added} /> : null}
      {asking ? (
        <form
          onSubmit={(event) => {
            event.preventDefault();
            run(asking, proof === "totp" ? { code } : { password });
          }}
        >
          {proof === "totp" ? (
            <OtpField
              length={6}
              value={code}
              onChange={setCode}
              label={t({ id: "account.factor.code", message: "Enter the 6-digit code of your authenticator app" })}
            />
          ) : (
            <TextField
              label={t({ id: "account.factor.password", message: "Your password" })}
              name="password"
              type="password"
              autoComplete="current-password"
              value={password}
              onChange={setPassword}
            />
          )}
          <Button variant="primary" type="submit" disabled={proof === "totp" && code.length < 6}>
            {t({ id: "account.factor.continue", message: "Continue" })}
          </Button>
          <Button variant="secondary" onClick={() => setAsking(null)}>
            {t({ id: "account.factor.cancel", message: "Cancel" })}
          </Button>
        </form>
      ) : (
        <>
          {added || factor.pending ? (
            <Button variant="primary" onClick={confirm}>
              {t({ id: "account.factor.confirm", message: "Confirm" })}
            </Button>
          ) : null}
          <Button variant="secondary" onClick={() => start("add")}>
            {factor.enrolled || factor.pending
              ? t({ id: "account.factor.addAnother", message: "Add a device" })
              : t({ id: "account.factor.add", message: "Set up" })}
          </Button>
          {factor.enrolled || factor.pending ? (
            <Button variant="secondary" onClick={() => start("remove")}>
              {t({ id: "account.factor.remove", message: "Remove" })}
            </Button>
          ) : null}
        </>
      )}
    </section>
  );
}

// Everything here comes from the add-on, so it is shown as text only, in a box
// that says who says it.
function AddOnMessage({ displayName, added }: { displayName: string; added: AddedFactor }) {
  const { t } = useLingui();
  const { text, values, qr } = added.display;
  const [svg, setSvg] = useState("");

  useEffect(() => {
    setSvg("");
    if (qr) {
      // A QR code that cannot be drawn leaves the text and the values.
      otpauthSVG(qr).then(setSvg).catch(() => setSvg(""));
    }
  }, [qr]);

  return (
    <fieldset>
      <legend>{t({ id: "account.factor.message", message: `Message from ${displayName}` })}</legend>
      {text ? <p dir="auto">{text}</p> : null}
      {svg ? <div dangerouslySetInnerHTML={{ __html: svg }} /> : null}
      {values?.map((entry) => (
        <p key={entry.label}>
          <span dir="auto">{entry.label}</span> <code dir="ltr">{entry.value}</code>
          <Button variant="secondary" onClick={() => navigator.clipboard.writeText(entry.value)}>
            {t({ id: "account.factor.copy", message: "Copy" })}
          </Button>
        </p>
      ))}
    </fieldset>
  );
}
