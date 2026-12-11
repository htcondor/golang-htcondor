// What the submit page tells its assistant about the draft, each turn.
//
// The assistant edits the draft through tools but cannot read the
// page, so anything the person did by hand -- above all, files picked
// from a connected account -- is invisible to it unless stated here.
// Without this it asked for the names of files already on screen.

/** How the table's rows are sourced; mirrors TableSource on the page. */
export type SubmitTableSource = 'manual' | 'count' | 'upload' | 'drive' | 'sheet';

export interface SubmitChatState {
  templateName: string;
  /** The active template's column names, in order. */
  columns: string[];
  tableSource: SubmitTableSource;
  manualRows: number;
  count: number;
  /** Files from a dropped directory or tarball. */
  uploadNames: string[];
  /** Per-job files picked from a connected account. */
  pickedNames: string[];
  /** Files from a connected account every job gets. */
  sharedPickedNames: string[];
  /** Where each job's output files go, as the page shows it, when the person chose a prefix. */
  outputPrefix?: string;
}

/** How many names are listed before the rest are only counted. */
const maxNames = 20;

function names(list: string[]): string {
  const shown = list.slice(0, maxNames).join(', ');
  return list.length > maxNames ? `${shown}, and ${list.length - maxNames} more` : shown;
}

/**
 * Whether the assistant's row tools would replace files the person
 * picked: the table is filled from a connected account and has files.
 */
export function rowsComeFromPickedFiles(s: Pick<SubmitChatState, 'tableSource' | 'pickedNames'>): boolean {
  return s.tableSource === 'drive' && s.pickedNames.length > 0;
}

/** The page context for the submit assistant. */
export function submitChatContext(s: SubmitChatState): string {
  const lines: string[] = [];
  lines.push(
    `Template: ${s.templateName ? `"${s.templateName}"` : '(unnamed)'}; columns: ${
      s.columns.length ? s.columns.join(', ') : '(none)'
    }.`,
  );

  switch (s.tableSource) {
    case 'drive': {
      if (s.pickedNames.length === 0) {
        lines.push(
          'Table: one job per file picked from a connected account, but none are picked yet. ' +
            'The person picks them with the "Add from ..." buttons in the Table section.',
        );
        break;
      }
      const first = s.columns[0];
      lines.push(
        `Table: one job per file picked from a connected account, ${s.pickedNames.length} picked: ${names(s.pickedNames)}.`,
      );
      lines.push(
        first
          ? `Each job's file arrives in its sandbox under that name, which the page puts in the template's first column, ${first}: refer to it as $(${first}).`
          : "The template has no columns, so nothing names each job's file: give it one with set_template_columns and refer to it as $(name).",
      );
      lines.push(
        'The page transfers these files itself. Do not call set_table_rows or set_table_count: they would replace the picked files.',
      );
      break;
    }
    case 'upload':
      lines.push(
        s.uploadNames.length
          ? `Table: one job per file from a dropped directory or tarball, ${s.uploadNames.length} files: ${names(s.uploadNames)}; each name goes in the first column.`
          : 'Table: one job per file from a dropped directory or tarball, but none is dropped yet.',
      );
      break;
    case 'count':
      lines.push(`Table: ${s.count} identical ${s.count === 1 ? 'job' : 'jobs'} (queue ${s.count}).`);
      break;
    case 'sheet':
      lines.push('Table: rows read from a spreadsheet in a connected account.');
      break;
    default:
      lines.push(`Table: entered by hand, ${s.manualRows} ${s.manualRows === 1 ? 'row' : 'rows'}.`);
  }

  if (s.sharedPickedNames.length) {
    lines.push(
      `Every job also gets these files from a connected account, transferred by the page: ${names(s.sharedPickedNames)}.`,
    );
  }
  if (s.outputPrefix) {
    lines.push(
      `Output: the page writes each job's output files under ${s.outputPrefix} by setting output_destination itself; ` +
        'do not set output_destination or transfer_output_remaps. Standard output and error still come back to the access point.',
    );
  }
  return lines.join('\n');
}
