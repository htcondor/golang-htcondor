'use client';

// Adding one of your own clusters: the install line to run on its login
// node. The agent prints the server's device verification link, which
// the server redirects to /annexes/approve for an agent's code
// (siteAgentApproveRedirect in siteagent_handlers.go); the approval is
// there, not here.

import { installCommand } from '@/lib/annexes';
import { CopyLine } from '@/components/CopyLine';
import { SubPanel } from './Panel';

export function AddCluster({ installURL }: { installURL: string }) {
  return (
    <SubPanel id="add-cluster" title="Add a cluster" description="Any Slurm cluster or HTCondor access point where you can log in. On its login node, run:">
      <CopyLine text={installCommand(installURL)} />
      <p className="text-sm text-gray-700">
        This installs the agent in <code className="font-mono text-xs">~/.local/bin</code> and
        prints a link. Open it to approve the agent and name the cluster. The agent then keeps
        running on the login node and connects out to this access point; nothing connects in to
        the cluster.
      </p>
    </SubPanel>
  );
}
