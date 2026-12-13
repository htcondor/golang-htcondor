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
import { CopyLine } from "@/components/CopyLine";
import { installCommand } from "@/lib/annexes";

export function TerminalSignIn({
  installURL,
  htcondorTools,
}: {
  installURL?: string;
  htcondorTools?: boolean;
}) {
  if (!installURL) return null;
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
      <p className="text-xs text-gray-500">
        <Link href="/docs/user/tokens#installing-htcondor-api" className="text-blue-700 underline hover:text-blue-900">
          Using the token
        </Link>
      </p>
    </div>
  );
}
