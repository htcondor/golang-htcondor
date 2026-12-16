// JoinBadge marks a request by somebody who has an account to join a
// project, among the access requests of people who have none.
export function JoinBadge() {
  return (
    <span className="ml-1 whitespace-nowrap rounded-sm bg-indigo-50 px-1 py-0.5 text-xs font-medium text-indigo-800 ring-1 ring-inset ring-indigo-200">
      join, existing account
    </span>
  );
}
