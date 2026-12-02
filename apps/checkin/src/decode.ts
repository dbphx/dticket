// One frame → QR text. The native BarcodeDetector first when the browser has one (Android Chrome), jsqr when it
// has none or it throws once (iOS Safari). Runs in decode.worker.ts; kept apart so it is testable.
import jsQR from 'jsqr';

export interface Detector { detect(img: ImageData): Promise<{ rawValue: string }[]> }

export interface Decoder { native: Detector | null }

export function makeDecoder(Native?: new (o: { formats: string[] }) => Detector): Decoder {
  try {
    return { native: Native ? new Native({ formats: ['qr_code'] }) : null };
  } catch {
    return { native: null };
  }
}

export async function decodeFrame(d: Decoder, img: ImageData): Promise<string | null> {
  if (d.native) {
    try {
      const hit = (await d.native.detect(img))[0]?.rawValue;
      if (hit) return hit;
      return null;
    } catch {
      d.native = null; // a detector that throws once is not trusted again: jsqr from now on
    }
  }
  return jsQR(img.data, img.width, img.height, { inversionAttempts: 'dontInvert' })?.data ?? null;
}
