import { useEffect, useState } from "react";
import { useLingui } from "@lingui/react/macro";
import { Alert, Button, Select, TextField } from "@bedrock/design";
import * as api from "../api";
import { errorDescriptor } from "../errorMessages";
import type { ProjectChoice, TokenGrant, TokenInfo } from "../types";
import { handleAccountError } from "./session";

// The most grants that the server takes.
const maxGrants = 16;
const emptyGrant: TokenGrant = { project: "", role: "" };

interface TokensSectionProps {
  csrf: string;
  onSessionExpired: () => void;
}

export function TokensSection({ csrf, onSessionExpired }: TokensSectionProps) {
  const { t } = useLingui();
  const [tokens, setTokens] = useState<TokenInfo[]>([]);
  const [description, setDescription] = useState("");
  const [created, setCreated] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [projects, setProjects] = useState<ProjectChoice[]>([]);
  // null is a token with every right of the user.
  const [grants, setGrants] = useState<TokenGrant[] | null>(null);

  const refresh = () => {
    api.listTokens().then(setTokens).catch((thrown: unknown) => handleAccountError(thrown, onSessionExpired, setError));
  };

  useEffect(refresh, []);
  useEffect(() => {
    api
      .listGrants()
      .then((choices) => setProjects(choices.projects))
      .catch((thrown: unknown) => handleAccountError(thrown, onSessionExpired, setError));
  }, []);

  const roleLabel = (role: string) => {
    switch (role) {
      case "owner":
        return t({ id: "account.tokens.role.owner", message: "Owner" });
      case "editor":
        return t({ id: "account.tokens.role.editor", message: "Editor" });
      case "viewer":
        return t({ id: "account.tokens.role.viewer", message: "Viewer" });
      default:
        return role;
    }
  };
  const setGrant = (at: number, grant: TokenGrant) => setGrants((rows) => rows && rows.map((row, i) => (i === at ? grant : row)));
  const incomplete = grants !== null && grants.some((grant) => !grant.project || !grant.role);

  return (
    <section>
      <h3>{t({ id: "account.tokens.title", message: "API tokens" })}</h3>
      {error ? <Alert tone="error">{t(errorDescriptor(error))}</Alert> : null}
      {created ? (
        <div>
          <p>{t({ id: "account.tokens.createdHint", message: "Copy this token now. You will not see it again." })}</p>
          <code>{created}</code>
          <Button variant="secondary" onClick={() => navigator.clipboard.writeText(created)}>
            {t({ id: "account.tokens.copy", message: "Copy" })}
          </Button>
          <Button variant="primary" onClick={() => setCreated(null)}>
            {t({ id: "account.done", message: "Done" })}
          </Button>
        </div>
      ) : (
        <form
          onSubmit={(event) => {
            event.preventDefault();
            setError(null);
            api
              .createToken(description, grants ?? undefined, null, csrf)
              .then((result) => {
                setCreated(result.token);
                setDescription("");
                setGrants(null);
                refresh();
              })
              .catch((thrown: unknown) => handleAccountError(thrown, onSessionExpired, setError));
          }}
        >
          <TextField
            label={t({ id: "account.tokens.descriptionLabel", message: "Description" })}
            name="description"
            value={description}
            onChange={setDescription}
          />
          {projects.length > 0 ? (
            <Select
              label={t({ id: "account.tokens.accessLabel", message: "Access" })}
              value={grants === null ? "all" : "limited"}
              onValueChange={(value) => setGrants(value === "limited" ? [emptyGrant] : null)}
              options={[
                { value: "all", label: t({ id: "account.tokens.access.all", message: "All my rights" }) },
                { value: "limited", label: t({ id: "account.tokens.access.limited", message: "Only chosen projects" }) },
              ]}
            />
          ) : null}
          {grants?.map((grant, at) => (
            <div key={at}>
              <Select
                label={t({ id: "account.tokens.projectLabel", message: "Project" })}
                value={grant.project}
                onValueChange={(project) => setGrant(at, { project, role: "" })}
                options={projects
                  .filter((project) => project.name === grant.project || !grants.some((row) => row.project === project.name))
                  .map((project) => ({ value: project.name, label: project.displayName ? `${project.displayName} (${project.name})` : project.name }))}
              />
              <Select
                label={t({ id: "account.tokens.roleLabel", message: "Role" })}
                value={grant.role}
                onValueChange={(role) => setGrant(at, { project: grant.project, role })}
                options={(projects.find((project) => project.name === grant.project)?.roles ?? []).map((role) => ({ value: role, label: roleLabel(role) }))}
              />
              {grants.length > 1 ? (
                <Button variant="secondary" onClick={() => setGrants(grants.filter((_, i) => i !== at))}>
                  {t({ id: "account.tokens.removeProject", message: "Remove project" })}
                </Button>
              ) : null}
            </div>
          ))}
          {grants !== null && grants.length < Math.min(projects.length, maxGrants) ? (
            <Button variant="secondary" onClick={() => setGrants([...grants, emptyGrant])}>
              {t({ id: "account.tokens.addProject", message: "Add project" })}
            </Button>
          ) : null}
          <Button variant="primary" type="submit" disabled={incomplete}>
            {t({ id: "account.tokens.create", message: "Create token" })}
          </Button>
        </form>
      )}
      {tokens.length === 0 ? (
        <p>{t({ id: "account.tokens.empty", message: "No tokens yet" })}</p>
      ) : (
        <ul>
          {tokens.map((token) => (
            <li key={token.id}>
              {token.description}
              {token.grants.length > 0 ? (
                <ul>
                  {token.grants.map((grant) => (
                    <li key={grant.project}>
                      <bdi>{grant.project}</bdi>: <bdi>{roleLabel(grant.role)}</bdi>
                    </li>
                  ))}
                </ul>
              ) : null}
              <Button
                variant="secondary"
                onClick={() => {
                  setError(null);
                  api
                    .revokeToken(token.id, csrf)
                    .then(refresh)
                    .catch((thrown: unknown) => handleAccountError(thrown, onSessionExpired, setError));
                }}
              >
                {t({ id: "account.tokens.revoke", message: "Revoke" })}
              </Button>
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}
