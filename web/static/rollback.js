// rollsBack tells which of a target's runs (newest first) hold an earlier version than
// the one there now. That is the newest run's commit even when the run failed: going back
// from a broken deploy is what a roll back is for.
//
// commits is the branch's newest commits, newest first. It is short and may be old or
// null, so it settles only the order of two commits it holds. For others, the one that
// was deployed first here is the earlier one.
export function rollsBack(runs, commits) {
  const now = runs.find(r => r.commit)?.commit; // one that failed before its checkout may have none
  const listed = c => (commits || []).findIndex(x => x.id === c);
  const first = c => runs.findLastIndex(r => r.commit === c);
  return r => {
    if (!r.commit || r.commit === now) return false;
    const a = listed(r.commit), b = listed(now);
    return a >= 0 && b >= 0 ? a > b : first(r.commit) > first(now);
  };
}
