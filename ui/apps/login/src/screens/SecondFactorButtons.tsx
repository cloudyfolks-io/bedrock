import { useLingui } from "@lingui/react/macro";
import { Button } from "@bedrock/design";
import type { Challenge, FactorChoice } from "../types";

// The recovery screen opens without a request. The error of the step before does not belong on it.
export function asRecovery({ error: _, ...challenge }: Challenge): Challenge {
  return { ...challenge, type: "recovery" };
}

interface SecondFactorButtonsProps {
  factors: FactorChoice[] | undefined;
  disabled: boolean;
  onStart: (method: string) => void;
}

export function SecondFactorButtons({ factors, disabled, onStart }: SecondFactorButtonsProps) {
  const { t } = useLingui();
  return (
    <>
      {(factors ?? []).map((factor) => {
        const displayName = factor.displayName;
        return (
          <Button key={factor.name} variant="secondary" type="button" disabled={disabled} onClick={() => onStart(factor.name)}>
            {t({ id: "login.secondFactor.use", message: `Use ${displayName}` })}
          </Button>
        );
      })}
    </>
  );
}
