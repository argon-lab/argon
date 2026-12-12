import { LocalLink, track } from "../funnel";
import { useState } from "react";
import { Link, useParams } from "react-router-dom";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, type UndoResult } from "../api";
import { useReadOnly } from "../hooks";
import {
  Badge,
  Button,
  ConfirmButton,
  ErrorNote,
  Json,
  Loading,
  Panel,
  Select,
} from "../ui";

export default function MergePlan() {
  const { project = "", id = "" } = useParams();
  const readOnly = useReadOnly();
  const qc = useQueryClient();
  const q = useQuery({
    queryKey: ["plan", id],
    queryFn: () => api.mergePlan(id),
  });
  const [strategy, setStrategy] = useState("");
  const [undoReview, setUndoReview] = useState<UndoResult | null>(null);

  const apply = useMutation({
    mutationFn: () => api.mergeApply(id, strategy || undefined),
    onSuccess: () => {
      track("first_merge");
      qc.invalidateQueries({ queryKey: ["plan", id] });
      qc.invalidateQueries({ queryKey: ["plans", project] });
      qc.invalidateQueries({ queryKey: ["branches", project] });
    },
  });

  // An applied merge is reverted on the branch it was applied to.
  const target = q.data?.target_branch ?? "";
  const undoDryRun = useMutation({
    mutationFn: () =>
      api.undo(project, target, { merge_plan_id: id, dry_run: true }),
    onSuccess: (res) => setUndoReview(res),
  });
  const undoApply = useMutation({
    mutationFn: () =>
      api.undo(project, target, { merge_plan_id: id, dry_run: false }),
    onSuccess: () => {
      setUndoReview(null);
      qc.invalidateQueries({ queryKey: ["plan", id] });
      qc.invalidateQueries({ queryKey: ["plans", project] });
      qc.invalidateQueries({ queryKey: ["branches", project] });
      qc.invalidateQueries({ queryKey: ["entries", project, target] });
      qc.invalidateQueries({ queryKey: ["history-asc", project, target] });
      qc.invalidateQueries({ queryKey: ["branch", project, target] });
      qc.invalidateQueries({ queryKey: ["tt-info", project, target] });
    },
  });

  const conflicts = q.data?.conflicts ?? [];
  const canApply = q.data?.status === "pending" && !q.data.write_back_guidance;
  const canUndo = q.data?.status === "applied";

  return (
    <div className="space-y-6">
      <nav className="font-mono text-xs text-brand-muted">
        <Link to="/" className="hover:text-brand-primary">
          projects
        </Link>{" "}
        /{" "}
        <Link to={`/p/${project}`} className="hover:text-brand-primary">
          {project}
        </Link>{" "}
        /{" "}
        <Link to={`/p/${project}/merges`} className="hover:text-brand-primary">
          merge plans
        </Link>{" "}
        / {id.slice(-8)}
      </nav>

      {q.isPending && <Loading what="plan" />}
      {q.isError && <ErrorNote error={q.error} />}
      {q.data && (
        <>
          <Panel
            title={`Plan · ${q.data.source_branch} → ${q.data.target_branch}`}
          >
            <div className="flex flex-wrap items-center gap-2 text-sm">
              <Badge>{q.data.status}</Badge>
              {q.data.strategy && <Badge>strategy: {q.data.strategy}</Badge>}
              <span className="font-mono text-xs text-brand-text-darker">
                source head {q.data.source_head} · target head{" "}
                {q.data.target_head} · base {q.data.base_lsn}
              </span>
              {q.data.applied_at && (
                <span className="font-mono text-xs text-brand-muted">
                  applied {new Date(q.data.applied_at).toLocaleString()}
                </span>
              )}
            </div>

            {!readOnly && canApply && (
              <div className="mt-4 flex flex-wrap items-center gap-2 border-t border-brand-edge pt-4">
                {conflicts.length > 0 && (
                  <>
                    <span className="font-mono text-[11px] text-brand-muted">
                      {conflicts.length} conflicts — pick a strategy
                    </span>
                    <Select
                      value={strategy}
                      onChange={setStrategy}
                      options={[
                        { value: "", label: "none (refuse on conflict)" },
                        { value: "theirs", label: "theirs (source wins)" },
                        { value: "ours", label: "ours (target wins)" },
                      ]}
                    />
                  </>
                )}
                <ConfirmButton
                  tone="solid"
                  disabled={apply.isPending}
                  onConfirm={() => apply.mutate()}
                >
                  apply merge
                </ConfirmButton>
                <span className="font-mono text-xs text-brand-muted">
                  applies this reviewed plan; refuses stale heads
                </span>
              </div>
            )}
            {apply.isSuccess && (
              <p className="mt-2 font-mono text-xs text-brand-primary">
                applied {apply.data.applied} changes
                {apply.data.conflicts_resolved > 0 &&
                  `, ${apply.data.conflicts_resolved} conflicts resolved`}
              </p>
            )}
            {apply.isSuccess && (
              <p className="mt-3 text-sm">
                <LocalLink>
                  Run this review with your own local database →
                </LocalLink>
              </p>
            )}
            {apply.isError && (
              <div className="mt-2">
                <ErrorNote error={apply.error} />
              </div>
            )}
            {!readOnly && canUndo && (
              <div className="mt-4 border-t border-brand-edge pt-4">
                {undoReview === null ? (
                  <div className="flex flex-wrap items-center gap-2">
                    <Button
                      disabled={undoDryRun.isPending || undoApply.isPending}
                      onClick={() => undoDryRun.mutate()}
                    >
                      Undo this merge
                    </Button>
                    <span className="font-mono text-xs text-brand-muted">
                      previews the revert first; nothing changes until you
                      confirm
                    </span>
                  </div>
                ) : (
                  <div className="space-y-2 text-sm">
                    <p className="font-mono text-xs">
                      Undo preview: {undoReview.compensations} documents would
                      be reverted
                      {undoReview.conflicts > 0 &&
                        `, ${undoReview.conflicts} conflicts`}
                      {undoReview.unrecoverable > 0 &&
                        `, ${undoReview.unrecoverable} unrecoverable`}
                    </p>
                    <div className="flex flex-wrap items-center gap-2">
                      <ConfirmButton
                        disabled={undoApply.isPending}
                        onConfirm={() => undoApply.mutate()}
                      >
                        confirm undo
                      </ConfirmButton>
                      <Button
                        disabled={undoApply.isPending}
                        onClick={() => setUndoReview(null)}
                      >
                        cancel
                      </Button>
                    </div>
                  </div>
                )}
                {undoDryRun.isError && <ErrorNote error={undoDryRun.error} />}
                {undoApply.isError && <ErrorNote error={undoApply.error} />}
                {undoApply.isSuccess && (
                  <p className="mt-2 font-mono text-xs text-brand-primary">
                    reverted {undoApply.data.restored ?? 0} restored,{" "}
                    {undoApply.data.deleted ?? 0} deleted
                  </p>
                )}
              </div>
            )}
            {q.data.write_back_guidance && (
              <p className="mt-3 break-words font-mono text-xs text-brand-muted">
                {q.data.write_back_guidance}
              </p>
            )}
            {(readOnly || !canApply) &&
              !apply.isSuccess &&
              (q.data.status === "writing_back" ||
                !q.data.write_back_guidance) && (
                <p className="mt-3 font-mono text-xs text-brand-muted">
                  {q.data.status === "writing_back" ? (
                    <>
                      This plan cannot be reused. Check the affected documents
                      on the source, let following catch up, then run{" "}
                      <code>argon merge preview</code> again for the sandbox.
                    </>
                  ) : (
                    <>CLI equivalent: argon merge apply {q.data.id}</>
                  )}
                </p>
              )}
          </Panel>

          <Panel title={`Changes · ${(q.data.changes ?? []).length}`}>
            <div className="space-y-2">
              {(q.data.changes ?? []).map((ch, i) => (
                <details key={i} className="border border-brand-edge">
                  <summary className="cursor-pointer px-3 py-2 font-mono text-xs">
                    <span
                      className={
                        ch.delete ? "text-red-400" : "text-brand-primary"
                      }
                    >
                      {ch.delete ? "delete" : "put"}
                    </span>{" "}
                    {ch.collection}/{ch.document_id}
                  </summary>
                  {ch.document && (
                    <div className="border-t border-brand-edge p-2">
                      <Json value={ch.document} />
                    </div>
                  )}
                </details>
              ))}
              {(q.data.changes ?? []).length === 0 && (
                <p className="text-sm text-brand-text-darker">
                  Nothing to merge.
                </p>
              )}
            </div>
          </Panel>

          {conflicts.length > 0 && (
            <Panel
              title={`Conflicts · ${conflicts.length} — never resolved silently`}
            >
              <div className="space-y-3">
                {conflicts.map((cf, i) => (
                  <div key={i} className="border border-red-400/40">
                    <p className="border-b border-brand-edge px-3 py-2 font-mono text-xs text-red-400">
                      {cf.collection}/{cf.document_id}
                    </p>
                    <div className="grid gap-2 p-2 md:grid-cols-3">
                      <div>
                        <p className="mb-1 font-mono text-[11px] text-brand-muted">
                          base
                        </p>
                        <Json value={cf.base ?? null} />
                      </div>
                      <div>
                        <p className="mb-1 font-mono text-[11px] text-brand-muted">
                          ours (target)
                        </p>
                        <Json value={cf.ours ?? null} />
                      </div>
                      <div>
                        <p className="mb-1 font-mono text-[11px] text-brand-muted">
                          theirs (source)
                        </p>
                        <Json value={cf.theirs ?? null} />
                      </div>
                    </div>
                  </div>
                ))}
              </div>
            </Panel>
          )}
        </>
      )}
    </div>
  );
}
