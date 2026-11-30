# Workflow write confirmation

Dependent writes require successful write ancestors. Reads, code, reports and
independent branches continue after failures. This applies to simulation as well
as deployed execution; simulation never looks up or submits a real UserOperation.

Before skipping a dependent write for a pending prerequisite, the VM checks each
stored UserOperation receipt once, with a five-second deadline for the entire
prerequisite. It never resubmits the prerequisite or starts another poll loop.
A prerequisite is reconciled once per execution leg; parallel successors share
the lookup and re-read the canonical execution step afterward. A stale lookup
cannot overwrite a newer confirmation. A newly confirmed success waits for the
same five-second RPC propagation delay as the live waiter, then updates the
original execution step and permits dependent writes. Already-confirmed steps
do not add another delay. A confirmed revert records USER_OP_EXECUTION_REVERTED
(4007) and skips the write. Pending, unavailable or malformed receipts remain unresolved (4006) and
skip the write (4008). Check the operation status before starting another run.
This check also runs when execution resumes after Await.

If a collector timer fires after an iteration has confirmed successfully, both
collectors preserve its output, receipt and gas instead of failing the loop.
Still-pending iterations retain a snapshot, including their operation hash, on
metadata.confirmationOutcomes. A resumed dependent write can reconcile these
snapshots. Resolving every pending iteration only clears
the loop failure when no unrelated iteration/collector failures remain. Loop
iterations keep their existing sequencing and do not become atomic groups.

Confirmation uses the runner node's chain configuration and EntryPoint, including
for ephemeral loop runners. A gateway checkpoint with no identifiable chain is
left unresolved rather than checked against an arbitrary default chain.

For contract-write receipts, status is the outer Ethereum transaction status.
An inner UserOperation revert therefore normally retains status 0x1; its receipt
executionStatus is failed, the method and step success are false, and the step
errorCode is 4007. An outer transaction revert has status 0x0. Only the matching
UserOperationRevertReason event from the resolved chain's EntryPoint is decoded.

Skipped writes have metadata.skipped=true and no transaction or gas. Their
output.data is an empty object, and node input/data variables exist for terminal
reports. The failed prerequisite retains its receipt, hash and actual effects.

After reconciling its prerequisite, a write loop resolves `inputVariable` once.
The prerequisite check and the runner use that same array. An empty array
completes successfully with `output.data = []`, including the ETH loop in a
token-only Sweep. A failed or unresolved prerequisite still blocks a loop
whose input is nonempty or cannot be resolved to an array.
