// A line diff for the compose editor, and its line endings. No DOM in here.

const MAX_CELLS = 2e6; // 8 MB for a moment; past that the changed part shows as one block

// diffLines returns [mark, line] pairs that turn a into b: " " kept, "-" removed, "+" added.
export function diffLines(a, b) {
  const x = a.split("\n"), y = b.split("\n");
  let start = 0, endX = x.length, endY = y.length;
  while (start < endX && start < endY && x[start] === y[start]) start++;
  while (endX > start && endY > start && x[endX - 1] === y[endY - 1]) { endX--; endY--; }
  const out = x.slice(0, start).map(l => [" ", l]);
  const n = endX - start, m = endY - start;
  let i = 0, j = 0;
  if (n * m <= MAX_CELLS) {
    // common[i][j]: the longest common run of lines from i and j to the end.
    const w = m + 1, common = new Uint32Array((n + 1) * w);
    for (let r = n - 1; r >= 0; r--) {
      for (let c = m - 1; c >= 0; c--) {
        common[r * w + c] = x[start + r] === y[start + c] ? common[(r + 1) * w + c + 1] + 1 : Math.max(common[(r + 1) * w + c], common[r * w + c + 1]);
      }
    }
    while (i < n && j < m) {
      if (x[start + i] === y[start + j]) { out.push([" ", x[start + i]]); i++; j++; }
      else if (common[(i + 1) * w + j] >= common[i * w + j + 1]) out.push(["-", x[start + i++]]);
      else out.push(["+", y[start + j++]]);
    }
  }
  while (i < n) out.push(["-", x[start + i++]]);
  while (j < m) out.push(["+", y[start + j++]]);
  for (let k = endX; k < x.length; k++) out.push([" ", x[k]]);
  return out;
}

// lineEnds says how a text ends its lines: "\n", "\r\n", or "mixed" for anything else.
export function lineEnds(text) {
  const ends = new Set(text.match(/\r\n|\r|\n/g));
  if (!ends.has("\r\n") && !ends.has("\r")) return "\n";
  return ends.size === 1 && ends.has("\r\n") ? "\r\n" : "mixed";
}

// onlyChanges keeps the changed lines with `around` lines on each side; ["…", n] stands
// for n lines left out.
export function onlyChanges(diff, around = 3) {
  const keep = new Uint8Array(diff.length);
  diff.forEach(([mark], i) => {
    if (mark !== " ") keep.fill(1, Math.max(0, i - around), i + around + 1);
  });
  const out = [];
  let skipped = 0;
  const flush = () => { if (skipped) out.push(["…", skipped]); skipped = 0; };
  diff.forEach((d, i) => {
    if (!keep[i]) { skipped++; return; }
    flush();
    out.push(d);
  });
  flush();
  return out;
}
