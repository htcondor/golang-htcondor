// Writing a batch's output files under a prefix in a Pelican federation.
//
// The execute node writes them: the submit file says
// output_destination, and HTCondor's Pelican plugin uploads each job's
// output files with the job's own credential. Nothing passes through
// this server, and no grant beyond the one that lists the namespace is
// needed. Standard output and error still come back to the access point.

import { getAttribute, setAttribute } from './submitFile';
import { hasDotSegment, objectPathProblem } from './picker';

/** A chosen prefix: the federation and the prefix's path in it. */
export interface OutputPrefix {
  /** pelican://<federation>, the chooser's reference_prefix. */
  federation: string;
  /** The prefix's path in the federation, without a trailing slash. */
  path: string;
}

/** Each job writes under a prefix of its own below the chosen one. */
export const PER_JOB_PREFIX = '$(ClusterId).$(ProcId)';

/** The output_destination a batch writing under p gets. */
export function outputDestination(p: OutputPrefix): string {
  return `${p.federation}${p.path}/${PER_JOB_PREFIX}/`;
}

/** How a reader sees where one job's files go. */
export function outputDestinationShown(p: OutputPrefix): string {
  return `${p.federation}${p.path}/<ClusterId>.<ProcId>/`;
}

/**
 * What stops a name extending a prefix, or null. Held to the same rule
 * as an object path, since it ends up in the same submit file.
 */
export function newSegmentProblem(name: string): string | null {
  if (hasDotSegment(`/${name}`)) return "This name reads as '.' or '..'.";
  if (name.includes('/')) return 'This name has a slash in it; add one segment at a time.';
  const problem = objectPathProblem(`/${name}`);
  return problem ? `This name ${problem}.` : null;
}

/** What stops a prefix's path being written into a submit file, or null. */
export function prefixPathProblem(path: string): string | null {
  if (!path.startsWith('/') || hasDotSegment(path)) {
    return `${path} is not a prefix this page can use.`;
  }
  const problem = objectPathProblem(path);
  return problem ? `${path} ${problem}.` : null;
}

/** `dir` extended by the segment `name`. */
export function childPath(dir: string, name: string): string {
  return `${dir.replace(/\/+$/, '')}/${name}`;
}

/**
 * Why a batch cannot both write its output under p and collect results
 * in a spreadsheet, or null. Results are read from a file the job
 * returns to the access point, and with an output destination it does
 * not.
 */
export function outputConflict(p: OutputPrefix | null, collectingResults: boolean): string | null {
  if (p && collectingResults) {
    return (
      'Results can go to a spreadsheet or the output files under a Pelican prefix, not both: ' +
      'with a prefix, the results file is written there and never reaches the spreadsheet.'
    );
  }
  return null;
}

/** The template's own output_destination, if it sets one. */
export function templateOutputDestination(body: string): string | undefined {
  return getAttribute(body, 'output_destination');
}

/** body with its output written under p, or unchanged when p is null. */
export function applyOutputPrefix(body: string, p: OutputPrefix | null): string {
  if (!p) return body;
  const problem = prefixPathProblem(p.path);
  if (problem) throw new Error(problem);
  return setAttribute(body, 'output_destination', outputDestination(p));
}
