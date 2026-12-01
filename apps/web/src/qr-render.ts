// The ticket QR, drawn on the buyer's screen: the signed text (DT1: + base45, spec 03 §3.1) in alphanumeric
// mode (base45 is the QR alphanumeric set), error correction M, a quiet zone of 4 modules, as an SVG of black
// modules on white (scales sharply to any size, "Phóng to QR").
import qrcode from 'qrcode-generator';

const NS = 'http://www.w3.org/2000/svg';
export const QUIET_ZONE = 4;

/** The SVG of `text`, or null when it cannot be one alphanumeric QR (a damaged copy: no QR rather than a wrong one). */
export function qrSvg(doc: Document, text: string, label: string): SVGSVGElement | null {
  if (!/^[0-9A-Z $%*+\-./:]+$/.test(text)) return null;
  let code: ReturnType<typeof qrcode>;
  try {
    code = qrcode(0, 'M');
    code.addData(text, 'Alphanumeric');
    code.make();
  } catch {
    return null;
  }
  const n = code.getModuleCount();
  const size = n + 2 * QUIET_ZONE;
  let d = '';
  for (let r = 0; r < n; r++) {
    for (let c = 0; c < n; c++) if (code.isDark(r, c)) d += `M${c + QUIET_ZONE} ${r + QUIET_ZONE}h1v1h-1z`;
  }
  const svg = doc.createElementNS(NS, 'svg');
  svg.setAttribute('class', 'qr');
  svg.setAttribute('viewBox', `0 0 ${size} ${size}`);
  svg.setAttribute('shape-rendering', 'crispEdges');
  svg.setAttribute('role', 'img');
  svg.setAttribute('aria-label', label);
  svg.setAttribute('data-mode', 'alphanumeric');
  svg.setAttribute('data-ecc', 'M');
  const bg = doc.createElementNS(NS, 'rect');
  bg.setAttribute('width', String(size));
  bg.setAttribute('height', String(size));
  bg.setAttribute('fill', '#ffffff');
  const fg = doc.createElementNS(NS, 'path');
  fg.setAttribute('class', 'dark');
  fg.setAttribute('fill', '#000000');
  fg.setAttribute('d', d);
  svg.append(bg, fg);
  return svg;
}
