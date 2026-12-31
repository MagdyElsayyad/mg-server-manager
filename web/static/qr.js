// A small QR code encoder (ISO/IEC 18004), so a secret never leaves the page to be drawn
// by somebody else's service. Bytes only, error level M, versions 1 to 20: up to 666
// bytes, several times what an authenticator link needs.

// Per version, from 1: error correction bytes in each block, and the number of blocks.
const EC_BYTES = [10, 16, 26, 18, 24, 16, 18, 22, 22, 26, 30, 22, 22, 24, 24, 28, 28, 26, 26, 26];
const BLOCKS = [1, 1, 1, 2, 2, 4, 4, 4, 5, 5, 5, 8, 9, 9, 10, 10, 11, 13, 14, 16];

// Which cells each mask flips, for row y and column x.
const MASKS = [
  (y, x) => (y + x) % 2 === 0,
  y => y % 2 === 0,
  (y, x) => x % 3 === 0,
  (y, x) => (y + x) % 3 === 0,
  (y, x) => (Math.floor(y / 2) + Math.floor(x / 3)) % 2 === 0,
  (y, x) => (y * x) % 2 + (y * x) % 3 === 0,
  (y, x) => ((y * x) % 2 + (y * x) % 3) % 2 === 0,
  (y, x) => ((y + x) % 2 + (y * x) % 3) % 2 === 0,
];

// Centres of the small alignment squares, on both axes.
function alignment(version) {
  if (version === 1) return [];
  const count = Math.floor(version / 7) + 2, last = version * 4 + 10;
  const step = Math.ceil((last - 6) / (count - 1) / 2) * 2;
  return [6, ...Array.from({ length: count - 1 }, (_, i) => last - (count - 2 - i) * step)];
}

// Bytes a version holds, data and error correction together.
function totalBytes(version) {
  let cells = (16 * version + 128) * version + 64; // without the three corners and timing lines
  if (version >= 2) {
    const n = Math.floor(version / 7) + 2;
    cells -= (25 * n - 10) * n - 55;
    if (version >= 7) cells -= 36;
  }
  return Math.floor(cells / 8);
}

// ---- error correction: Reed-Solomon over GF(256) ----

const EXP = [], LOG = [];
for (let i = 0, v = 1; i < 255; i++) {
  EXP[i] = v; LOG[v] = i;
  v = v << 1 ^ (v > 127 ? 0x11d : 0);
}
const mul = (a, b) => a && b ? EXP[(LOG[a] + LOG[b]) % 255] : 0;

function errorBytes(data, n) {
  let gen = [1]; // (x - 2^0)(x - 2^1)…, highest power first
  for (let i = 0; i < n; i++) gen = [...gen, 0].map((c, j) => c ^ mul(gen[j - 1] || 0, EXP[i]));
  const rest = [...data, ...Array(n).fill(0)];
  for (let i = 0; i < data.length; i++) {
    const lead = rest[i];
    if (lead) gen.forEach((g, j) => { rest[i + j] ^= mul(g, lead); });
  }
  return rest.slice(data.length);
}

// The text as the bytes to draw: mode, length, text and padding, split into blocks that
// are then dealt out byte by byte.
function codewords(bytes) {
  const lengthBits = v => v < 10 ? 8 : 16;
  const room = v => totalBytes(v) - EC_BYTES[v - 1] * BLOCKS[v - 1];
  let version = 1;
  while (version <= BLOCKS.length && 4 + lengthBits(version) + bytes.length * 8 > room(version) * 8) version++;
  if (version > BLOCKS.length) throw new Error("the text is too long for a QR code");

  let bits = "0100" + bytes.length.toString(2).padStart(lengthBits(version), "0");
  for (const b of bytes) bits += b.toString(2).padStart(8, "0");
  bits += "0".repeat(Math.min(4, room(version) * 8 - bits.length));
  bits = bits.padEnd(Math.ceil(bits.length / 8) * 8, "0");
  const data = bits.match(/.{8}/g).map(b => parseInt(b, 2));
  for (let pad = 0xec; data.length < room(version); pad ^= 0xec ^ 0x11) data.push(pad);

  // The last blocks are one byte longer when the data does not divide evenly.
  const count = BLOCKS[version - 1], short = Math.floor(data.length / count), longer = data.length % count;
  const blocks = [];
  for (let i = 0, at = 0; i < count; i++) {
    const size = short + (i >= count - longer ? 1 : 0);
    blocks.push(data.slice(at, at + size));
    at += size;
  }
  const ec = blocks.map(b => errorBytes(b, EC_BYTES[version - 1]));
  const deal = (list, n) => Array.from({ length: n }, (_, i) => list.map(b => b[i])).flat().filter(b => b !== undefined);
  return { version, words: [...deal(blocks, short + 1), ...deal(ec, EC_BYTES[version - 1])] };
}

// ---- drawing ----

// 15 or 18 bits: value, then its remainder by the code's polynomial.
function withCheck(value, bits, poly) {
  let rest = value;
  for (let i = 0; i < bits; i++) rest = rest << 1 ^ (rest >> (bits - 1) ? poly : 0);
  return value << bits | rest;
}

// How hard a pattern is to read: long runs, 2×2 squares, shapes like the corners, and
// too much of one colour all count against it.
function penalty(m) {
  const size = m.length;
  let score = 0, dark = 0;
  for (const line of [...m, ...m.map((_, x) => m.map(row => row[x]))]) {
    const s = line.map(Number).join("");
    for (const run of s.match(/0+|1+/g)) if (run.length >= 5) score += run.length - 2;
    const wide = "0000" + s + "0000"; // the quiet zone counts as light
    for (let i = 0; i + 11 <= wide.length; i++) {
      const part = wide.slice(i, i + 11);
      if (part === "10111010000" || part === "00001011101") score += 40;
    }
  }
  for (let y = 0; y < size; y++) for (let x = 0; x < size; x++) {
    dark += m[y][x];
    if (y && x && m[y][x] === m[y - 1][x] && m[y][x] === m[y][x - 1] && m[y][x] === m[y - 1][x - 1]) score += 3;
  }
  return score + Math.floor(Math.abs(dark * 20 - size * size * 10) / (size * size)) * 10;
}

// qrMatrix(text) returns rows of booleans, true for a dark cell, without the light border
// of 4 cells a scanner needs. mask picks one of the 8 masks; by default the best is used.
export function qrMatrix(text, mask) {
  const { version, words } = codewords(new TextEncoder().encode(text));
  const size = version * 4 + 17;
  const cells = Array.from({ length: size }, () => Array(size).fill(false));
  const fixed = Array.from({ length: size }, () => Array(size).fill(false)); // not data, never masked
  const set = (y, x, on) => { if (cells[y]?.[x] !== undefined) { cells[y][x] = !!on; fixed[y][x] = true; } };

  for (let i = 0; i < size; i++) { set(6, i, i % 2 === 0); set(i, 6, i % 2 === 0); }
  for (const [cy, cx] of [[3, 3], [3, size - 4], [size - 4, 3]]) {
    for (let y = -4; y <= 4; y++) for (let x = -4; x <= 4; x++) {
      const ring = Math.max(Math.abs(y), Math.abs(x));
      set(cy + y, cx + x, ring !== 2 && ring !== 4);
    }
  }
  const spots = alignment(version), end = spots.at(-1);
  for (const cy of spots) for (const cx of spots) {
    if ((cy === 6 && cx === 6) || (cy === 6 && cx === end) || (cy === end && cx === 6)) continue; // the corners
    for (let y = -2; y <= 2; y++) for (let x = -2; x <= 2; x++) set(cy + y, cx + x, Math.max(Math.abs(y), Math.abs(x)) !== 1);
  }
  if (version >= 7) {
    const v = withCheck(version, 12, 0x1f25);
    for (let i = 0; i < 18; i++) {
      const a = Math.floor(i / 3), b = size - 11 + i % 3, on = v >> i & 1;
      set(a, b, on); set(b, a, on);
    }
  }
  const format = n => { // level M is 0; written twice
    const f = withCheck(n, 10, 0x537) ^ 0x5412;
    for (let i = 0; i < 15; i++) {
      const on = f >> i & 1;
      set(i < 6 ? i : i < 8 ? i + 1 : size - 15 + i, 8, on);
      set(8, i < 8 ? size - 1 - i : i < 9 ? 7 : 14 - i, on);
    }
    set(size - 8, 8, true);
  };
  format(0); // takes its cells before the data is laid out

  // Two columns at a time from the right, up and down in turn, around the timing line.
  let bit = 0;
  for (let right = size - 1, up = true; right > 0; right -= 2, up = !up) {
    if (right === 6) right = 5;
    for (let i = 0; i < size; i++) for (const x of [right, right - 1]) {
      const y = up ? size - 1 - i : i;
      if (fixed[y][x]) continue;
      cells[y][x] = (words[bit >> 3] >> (7 - (bit & 7)) & 1) === 1; // past the end: light
      bit++;
    }
  }

  const masked = n => {
    format(n);
    return cells.map((row, y) => row.map((on, x) => on !== (!fixed[y][x] && MASKS[n](y, x))));
  };
  if (mask !== undefined) return masked(mask);
  return MASKS.map((_, n) => masked(n)).reduce((best, m) => {
    const score = penalty(m);
    return !best || score < best.score ? { m, score } : best;
  }, null).m;
}
