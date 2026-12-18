"use client";

// Signing in from a terminal: the one-line install of htcondor-api.
//
// It sits under "Apps connected to your account" because that is what it
// makes: once the person signs in, htcondor-api is one of the apps listed
// there, and that list is where it is disconnected.
//
// Rendered only when the server sends the install URL, which it does only
// where it serves the script.

import Link from "next/link";
import { useState } from "react";
import { CopyLine } from "@/components/CopyLine";
import { installCommand } from "@/lib/annexes";

/** The command that fetches an HTCondor token naming project. */
export function tokenFetchCommand(origin: string, project: string): string {
  return `htcondor-api token fetch ${origin} --project ${project}`;
}

export function TerminalSignIn({
  installURL,
  htcondorTools,
  projects,
  defaultProject,
  projectOptional,
}: {
  installURL?: string;
  htcondorTools?: boolean;
  /** The projects this account's HTCondor tokens may name. */
  projects?: string[];
  /** The one they name when none is asked for. */
  defaultProject?: string;
  /** Tokens name no project unless one is asked for (a records account). */
  projectOptional?: boolean;
}) {
  const choices = projects ?? [];
  const [project, setProject] = useState(
    projectOptional
      ? ""
      : defaultProject && choices.includes(defaultProject)
        ? defaultProject
        : (choices[0] ?? ""),
  );
  if (!installURL) return null;
  const origin = typeof window === "undefined" ? "" : window.location.origin;
  return (
    <div className="space-y-2 pt-2" data-testid="terminal-sign-in">
      <h3 className="text-sm font-semibold text-gray-900">Sign in from a terminal</h3>
      <p className="text-sm text-gray-500">
        On a Linux or macOS computer, this installs <code>htcondor-api</code> in{" "}
        <code>~/.local/bin</code> and signs you in.
        {htcondorTools && " The HTCondor tools on that computer then act as you here."} Once
        you are signed in, <code>htcondor-api</code> appears in the list above.
      </p>
      <CopyLine text={installCommand(installURL)} />
      {htcondorTools && !projectOptional && choices.length === 1 && (
        <p className="text-sm text-gray-500" data-testid="token-project">
          Its HTCondor tokens name project <code>{choices[0]}</code>; jobs they submit belong to it.
        </p>
      )}
      {htcondorTools && projectOptional && choices.length > 0 && (
        <div className="space-y-1" data-testid="token-project-picker">
          <p className="text-xs text-gray-500">
            Its HTCondor tokens name no project. For tokens that name one, pick it and run:
          </p>
          <label className="block text-sm text-gray-700">
            <span className="font-medium">Project for HTCondor tokens</span>{" "}
            <select
              className="ml-1 rounded border border-gray-300 px-2 py-1 text-sm"
              value={project}
              onChange={(e) => setProject(e.target.value)}
            >
              <option value="">No project</option>
              {choices.map((p) => (
                <option key={p} value={p}>
                  {p}
                </option>
              ))}
            </select>
          </label>
          {project && <CopyLine text={tokenFetchCommand(origin, project)} />}
        </div>
      )}
      {htcondorTools && !projectOptional && choices.length > 1 && (
        <div className="space-y-1" data-testid="token-project-picker">
          <label className="block text-sm text-gray-700">
            <span className="font-medium">Project for HTCondor tokens</span>{" "}
            <select
              className="ml-1 rounded border border-gray-300 px-2 py-1 text-sm"
              value={project}
              onChange={(e) => setProject(e.target.value)}
            >
              {choices.map((p) => (
                <option key={p} value={p}>
                  {p}
                </option>
              ))}
            </select>
          </label>
          <p className="text-xs text-gray-500">
            Jobs a token submits must belong to the project it names. To switch, run:
          </p>
          <CopyLine text={tokenFetchCommand(origin, project)} />
        </div>
      )}
      <p className="text-xs text-gray-500">
        <Link href="/docs/user/tokens#installing-htcondor-api" className="text-blue-700 underline hover:text-blue-900">
          Using the token
        </Link>
      </p>
    </div>
  );
}
