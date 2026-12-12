// Compile-time regression check for "Undo this merge" (issue #293).
// `api.undo` must accept the merge-plan form { merge_plan_id, dry_run } as
// well as the LSN form. Before that change this file fails to type-check, so
// `npm --prefix web run build` reports a TS error.
import { api, type UndoResult } from "./api";

export function undoMergeContract(
  project: string,
  branch: string,
  planId: string,
): Promise<UndoResult> {
  return api.undo(project, branch, { merge_plan_id: planId, dry_run: true });
}
