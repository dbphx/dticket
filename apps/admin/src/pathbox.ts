// The bounding box of an SVG path (zone labels, previews). Same function as apps/web/src/zonemap.ts pathBox.

/**
 * The bounding box of an SVG path, from its absolute and relative M/L/H/V/C/S/Q/T/Z points (arcs and curves
 * by their end and control points: close enough to place a label). null when it holds no point.
 */
export function pathBox(d: string): { x: number; y: number; w: number; h: number } | null {
  const tokens = d.match(/[MmLlHhVvCcSsQqTtAaZz]|-?(?:\d+\.?\d*|\.\d+)(?:[eE][-+]?\d+)?/g) ?? [];
  let cmd = 'M';
  let x = 0, y = 0, sx = 0, sy = 0;
  let minX = Infinity, minY = Infinity, maxX = -Infinity, maxY = -Infinity;
  const see = (px: number, py: number) => {
    minX = Math.min(minX, px); minY = Math.min(minY, py); maxX = Math.max(maxX, px); maxY = Math.max(maxY, py);
  };
  const nums: number[] = [];
  const flush = () => {
    const rel = cmd === cmd.toLowerCase();
    const C = cmd.toUpperCase();
    const take = (n: number) => nums.splice(0, n);
    const per: Record<string, number> = { M: 2, L: 2, T: 2, H: 1, V: 1, C: 6, S: 4, Q: 4, A: 7 };
    const n = per[C];
    if (!n) return;
    let first = true;
    while (nums.length >= n) {
      const a = take(n);
      if (C === 'H') x = rel ? x + a[0]! : a[0]!;
      else if (C === 'V') y = rel ? y + a[0]! : a[0]!;
      else if (C === 'A') { x = rel ? x + a[5]! : a[5]!; y = rel ? y + a[6]! : a[6]!; }
      else {
        for (let i = 0; i + 1 < n - 2; i += 2) see(rel ? x + a[i]! : a[i]!, rel ? y + a[i + 1]! : a[i + 1]!); // control points
        x = rel ? x + a[n - 2]! : a[n - 2]!;
        y = rel ? y + a[n - 1]! : a[n - 1]!;
      }
      if (C === 'M' && first) { sx = x; sy = y; }
      see(x, y);
      first = false;
      if (C === 'M') cmd = rel ? 'l' : 'L'; // extra pairs after M are lines
    }
  };
  for (const tk of tokens) {
    if (/[A-Za-z]/.test(tk)) {
      flush();
      nums.length = 0;
      cmd = tk;
      if (tk === 'Z' || tk === 'z') { x = sx; y = sy; }
    } else nums.push(Number(tk));
  }
  flush();
  return Number.isFinite(minX) ? { x: minX, y: minY, w: maxX - minX, h: maxY - minY } : null;
}
