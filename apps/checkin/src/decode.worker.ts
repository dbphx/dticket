// QR decoding off the main thread (spec 03 §4.9): takes the cropped RGBA frame, answers {id, text | null}.
import { decodeFrame, makeDecoder, type Detector } from './decode.js';

declare const BarcodeDetector: (new (o: { formats: string[] }) => Detector) | undefined;

const decoder = makeDecoder(typeof BarcodeDetector === 'undefined' ? undefined : BarcodeDetector);

self.onmessage = async (e: MessageEvent<{ id: number; buf: ArrayBuffer; w: number; h: number }>) => {
  const { id, buf, w, h } = e.data;
  const text = await decodeFrame(decoder, new ImageData(new Uint8ClampedArray(buf), w, h));
  (self as unknown as { postMessage(m: unknown): void }).postMessage({ id, text });
};
