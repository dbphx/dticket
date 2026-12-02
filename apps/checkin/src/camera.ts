// The camera (spec 03 §4.9): rear camera 1280×720, the centre 60 % of each frame decoded in a Worker at ~10 fps,
// torch when the track supports it, Wake Lock while on shift, camera off after 60 s with no QR (tap to resume).
export const IDLE_MS = 60_000;
const CROP = 0.6;
const TICK_MS = 100;

export type CameraStart = 'ok' | 'denied' | 'unsupported';

export class Camera {
  private stream: MediaStream | null = null;
  private worker: Worker | null = null;
  private timer: ReturnType<typeof setInterval> | null = null;
  private idle: ReturnType<typeof setTimeout> | null = null;
  private wake: { release(): Promise<void> } | null = null;
  private busy = false;
  private seq = 0;
  private canvas = document.createElement('canvas');

  constructor(private readonly video: HTMLVideoElement, private readonly h: { onText(text: string): void; onIdle(): void }) {}

  get running(): boolean { return this.stream !== null; }

  get torchSupported(): boolean {
    const t = this.stream?.getVideoTracks()[0];
    return !!t && 'getCapabilities' in t && !!(t.getCapabilities() as { torch?: boolean }).torch;
  }

  async start(): Promise<CameraStart> {
    if (this.stream) return 'ok';
    if (!navigator.mediaDevices?.getUserMedia) return 'unsupported';
    try {
      this.stream = await navigator.mediaDevices.getUserMedia({ video: { facingMode: 'environment', width: 1280, height: 720 }, audio: false });
    } catch {
      return 'denied';
    }
    this.video.srcObject = this.stream;
    this.video.setAttribute('playsinline', '');
    this.video.muted = true;
    await this.video.play().catch(() => undefined);
    this.worker = new Worker(new URL('./decode.worker.ts', import.meta.url), { type: 'module' });
    this.worker.onmessage = (e: MessageEvent<{ id: number; text: string | null }>) => {
      this.busy = false;
      if (e.data.text) {
        this.touch();
        this.h.onText(e.data.text);
      }
    };
    this.timer = setInterval(() => this.grab(), TICK_MS);
    this.touch();
    void this.lockScreen();
    return 'ok';
  }

  private touch(): void {
    if (this.idle) clearTimeout(this.idle);
    this.idle = setTimeout(() => {
      this.stop();
      this.h.onIdle();
    }, IDLE_MS);
  }

  private grab(): void {
    const v = this.video;
    if (this.busy || !this.worker || v.readyState < 2 || !v.videoWidth) return;
    const sw = Math.floor(v.videoWidth * CROP);
    const sh = Math.floor(v.videoHeight * CROP);
    const c = this.canvas;
    c.width = sw;
    c.height = sh;
    const ctx = c.getContext('2d', { willReadFrequently: true });
    if (!ctx) return;
    ctx.drawImage(v, Math.floor((v.videoWidth - sw) / 2), Math.floor((v.videoHeight - sh) / 2), sw, sh, 0, 0, sw, sh);
    const img = ctx.getImageData(0, 0, sw, sh);
    this.busy = true;
    this.worker.postMessage({ id: ++this.seq, buf: img.data.buffer, w: sw, h: sh }, [img.data.buffer]);
  }

  async setTorch(on: boolean): Promise<boolean> {
    const t = this.stream?.getVideoTracks()[0];
    if (!t || !this.torchSupported) return false;
    try {
      await t.applyConstraints({ advanced: [{ torch: on } as MediaTrackConstraintSet] });
      return true;
    } catch {
      return false;
    }
  }

  private async lockScreen(): Promise<void> {
    try {
      this.wake = (await (navigator as unknown as { wakeLock?: { request(t: 'screen'): Promise<{ release(): Promise<void> }> } }).wakeLock?.request('screen')) ?? null;
    } catch {
      this.wake = null;
    }
  }

  /** The page came back to the front: the browser drops the wake lock when hidden. */
  async relock(): Promise<void> {
    if (this.stream) await this.lockScreen();
  }

  stop(): void {
    if (this.timer) clearInterval(this.timer);
    if (this.idle) clearTimeout(this.idle);
    this.timer = this.idle = null;
    this.worker?.terminate();
    this.worker = null;
    this.busy = false;
    this.stream?.getTracks().forEach((t) => t.stop());
    this.stream = null;
    this.video.srcObject = null;
    void this.wake?.release().catch(() => undefined);
    this.wake = null;
  }
}
