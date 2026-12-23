import { useState } from "react";
import { useLingui } from "@lingui/react/macro";
import { Alert, Button, Card, TextField } from "@bedrock/design";
import * as api from "../api";
import { errorDescriptor } from "../errorMessages";
import { useAnswer, useFocusFirstField, useFocusOnError } from "../useAnswer";
import type { ScreenProps } from "../screens";

export function Username({ challenge, onChallenge }: ScreenProps) {
  const { t } = useLingui();
  const [username, setUsername] = useState("");
  const [starting, setStarting] = useState(false);
  const { error: answerError, submit } = useAnswer(onChallenge);
  const error = answerError ?? challenge.error?.code;
  const fieldRef = useFocusFirstField();
  const errorRef = useFocusOnError(Boolean(error));

  return (
    <Card title={t({ id: "login.username.title", message: "Sign in" })}>
      {error ? (
        <div ref={errorRef}>
          <Alert tone="error">{t(errorDescriptor(error))}</Alert>
        </div>
      ) : null}
      <form
        onSubmit={(event) => {
          event.preventDefault();
          if (starting) {
            return;
          }
          submit(api.answer({ type: "username", username }, challenge.csrf ?? ""));
        }}
      >
        <div ref={fieldRef}>
          <TextField
            label={t({ id: "login.username.label", message: "Username" })}
            name="username"
            autoComplete="username"
            value={username}
            onChange={setUsername}
          />
        </div>
        <Button variant="primary" type="submit" disabled={starting}>
          {t({ id: "login.username.continue", message: "Continue" })}
        </Button>
        {challenge.saxess ? (
          <Button
            variant="secondary"
            type="button"
            disabled={starting || !username.trim()}
            onClick={() => {
              submit(api.answer({ type: "saxess-start", username }, challenge.csrf ?? ""));
            }}
          >
            {t({ id: "login.saxess.start", message: "Sign in with sAxess Pro" })}
          </Button>
        ) : null}
        {(challenge.signInMethods ?? []).map((method) => {
          const displayName = method.displayName;
          return (
            <Button
              key={method.name}
              variant="secondary"
              type="button"
              disabled={starting || !username.trim()}
              onClick={() => {
                setStarting(true);
                void submit(api.factor({ type: "factor-start", method: method.name, username }, challenge.csrf ?? "")).finally(() =>
                  setStarting(false),
                );
              }}
            >
              {t({ id: "login.factor.start", message: `Sign in with ${displayName}` })}
            </Button>
          );
        })}
      </form>
      <p role="status">{starting ? t({ id: "login.factor.starting", message: "Starting sign-in…" }) : null}</p>
      {(challenge.providers ?? []).map((provider) => (
        <Button
          key={provider.name}
          variant="secondary"
          disabled={starting}
          onClick={() => {
            submit(api.answer({ type: "providers", provider: provider.name }, challenge.csrf ?? ""));
          }}
        >
          {provider.displayName}
        </Button>
      ))}
    </Card>
  );
}
