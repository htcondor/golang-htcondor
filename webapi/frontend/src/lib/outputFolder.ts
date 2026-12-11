// Sending a batch's output files to a folder in a Pelican federation.
//
// The execute node writes them: the submit file says
// output_destination, and HTCondor's Pelican plugin uploads each job's
// output files with the job's own credential. Nothing passes through
// this server, and no grant beyond the one that lists the folder is
// needed. Standard output and error still come back to the access point.

import { getAttribute, setAttribute } from './submitFile';
import { hasDotSegment, nameProblem } from './picker';

/** A chosen folder: the federation prefix and the folder's path. */
export interface OutputFolder {
  /** pelican://<federation>, the chooser's reference_prefix. */
  prefix: string;
  /** The folder's path in the federation, without a trailing slash. */
  path: string;
}

/** Each job writes into its own folder under the chosen one. */
export const PER_JOB_FOLDER = '$(ClusterId).$(ProcId)';

/** The output_destination a batch writing to f gets. */
export function outputDestination(f: OutputFolder): string {
  return `${f.prefix}${f.path}/${PER_JOB_FOLDER}/`;
}

/** How a reader sees where one job's files go. */
export function outputDestinationShown(f: OutputFolder): string {
  return `${f.prefix}${f.path}/<ClusterId>.<ProcId>/`;
}

/**
 * What stops a name being a new folder, or null. Held to the same rule
 * as a picked file's name, since it ends up in the same submit file.
 */
export function newFolderProblem(name: string): string | null {
  const problem = nameProblem(name);
  if (problem) return `This name ${problem}.`;
  if (hasDotSegment(`/${name}`)) return "This name reads as a '.' or '..' folder.";
  return null;
}

/** What stops a folder's path being written into a submit file, or null. */
export function folderPathProblem(path: string): string | null {
  if (!path.startsWith('/') || hasDotSegment(path)) {
    return `${path} is not a folder path this page can use.`;
  }
  for (const segment of path.split('/').slice(1)) {
    const problem = nameProblem(segment);
    if (problem) return `The folder "${segment}" ${problem}.`;
  }
  return null;
}

/** The path of `name` inside `dir`. */
export function childPath(dir: string, name: string): string {
  return `${dir.replace(/\/+$/, '')}/${name}`;
}

/**
 * Why a batch cannot both send its output to f and collect results in
 * a spreadsheet, or null. Results are read from a file the job returns
 * to the access point, and with an output destination it does not.
 */
export function outputConflict(f: OutputFolder | null, collectingResults: boolean): string | null {
  if (f && collectingResults) {
    return (
      'Results can go to a spreadsheet or the output files to a Pelican folder, not both: ' +
      'with a folder, the results file goes there and never reaches the spreadsheet.'
    );
  }
  return null;
}

/** The template's own output_destination, if it sets one. */
export function templateOutputDestination(body: string): string | undefined {
  return getAttribute(body, 'output_destination');
}

/** body with its output going to f, or unchanged when f is null. */
export function applyOutputFolder(body: string, f: OutputFolder | null): string {
  if (!f) return body;
  const problem = folderPathProblem(f.path);
  if (problem) throw new Error(problem);
  return setAttribute(body, 'output_destination', outputDestination(f));
}
