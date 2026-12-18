import { utf8ByteLength } from "./Crypto";
import { closeError, ErrorCodes, MeshCallError } from "./Errors";
import { Frame } from "./Frame";
import { MeshCallWebSocket, SocketClosed } from "./Transport";

/** Converts a transport error into the protocol MeshCallError. */
export function connectionError(err: Error): MeshCallError {
  if (err instanceof MeshCallError) {
    return err;
  }
  if (err instanceof SocketClosed) {
    const mapped: MeshCallError | null = closeError(err.code, err.reason);
    if (mapped !== null) {
      return mapped;
    }
    return MeshCallError.lost();
  }
  return MeshCallError.lost("Connection was lost: " + err.message);
}

class PendingFrame {
  public readonly kind: string;
  public readonly text: string;
  public readonly seq: number;
  public readonly resolve: () => void;
  public readonly reject: (err: MeshCallError) => void;
  public settled: boolean = false;

  public constructor(
    kind: string,
    text: string,
    seq: number,
    resolve: () => void,
    reject: (err: MeshCallError) => void,
  ) {
    this.kind = kind;
    this.text = text;
    this.seq = seq;
    this.resolve = resolve;
    this.reject = reject;
  }

  public succeed(): void {
    if (this.settled) {
      return;
    }
    this.settled = true;
    this.resolve();
  }

  public fail(err: MeshCallError): void {
    if (this.settled) {
      return;
    }
    this.settled = true;
    this.reject(err);
  }
}

/**
 * Serializes outbound frames with control-frame priority and per-call
 * round-robin scheduling (or strict FIFO queue order on E2E connections so
 * sealed counters never drift past the replay window).
 */
export class FrameWriter {
  private readonly socket: MeshCallWebSocket;
  private readonly maxFrameSize: number;
  private readonly ordered: boolean;
  private controls: Array<PendingFrame> = [];
  private calls: Map<string, Array<PendingFrame>> = new Map<string, Array<PendingFrame>>();
  private order: Array<string> = [];
  private sequence: number = 0;
  private draining: boolean = false;
  private closedError: MeshCallError | null = null;

  public constructor(socket: MeshCallWebSocket, maxFrameSize: number, ordered: boolean = false) {
    this.socket = socket;
    this.maxFrameSize = maxFrameSize;
    this.ordered = ordered;
  }

  public send(frame: Frame): Promise<void> {
    return this.enqueue(frame);
  }

  /** Synchronously queues a frame and returns a promise settling once handed to the socket. */
  public enqueue(frame: Frame): Promise<void> {
    if (this.closedError !== null) {
      return Promise.reject(this.closedError);
    }
    const text: string = frame.encoded();
    const size: number = utf8ByteLength(text);
    const callId: string | undefined = frame.callId;

    if (frame.kind === "call.cancel" && callId !== undefined && this.cancelQueuedCall(callId)) {
      return Promise.resolve();
    }
    if (size > this.maxFrameSize) {
      const err: MeshCallError = MeshCallError.detailed(
        ErrorCodes.RESOURCE_EXHAUSTED,
        "Not sent: " + frame.kind + " is " + size.toString() + " bytes, limit " + this.maxFrameSize.toString(),
        "client",
        "frame_too_large",
        false,
      );
      return Promise.reject(err);
    }

    let resolveFn: () => void = () => {};
    let rejectFn: (e: MeshCallError) => void = (_e: MeshCallError) => {};
    const promise = new Promise<void>((res: () => void, rej: (e: Error) => void) => {
      resolveFn = res;
      rejectFn = (e: MeshCallError) => rej(e);
    });
    // Prevent unhandled rejections if caller intentionally ignores fire-and-forget enqueue.
    promise.catch(() => {});

    if (callId !== undefined && (!frame.isControl || this.calls.has(callId))) {
      this.sequence++;
      const pending = new PendingFrame(frame.kind, text, this.sequence, resolveFn, rejectFn);
      let queue: Array<PendingFrame> | undefined = this.calls.get(callId);
      if (queue === undefined) {
        queue = [];
        this.calls.set(callId, queue);
        this.order.push(callId);
      }
      queue.push(pending);
    } else {
      const pending = new PendingFrame(frame.kind, text, 0, resolveFn, rejectFn);
      this.controls.push(pending);
    }

    if (!this.draining) {
      this.draining = true;
      this.drain();
    }
    return promise;
  }

  private cancelQueuedCall(callId: string): boolean {
    const queue: Array<PendingFrame> | undefined = this.calls.get(callId);
    if (queue === undefined) {
      return false;
    }
    this.calls.delete(callId);
    const nextOrder: Array<string> = [];
    for (let i = 0; i < this.order.length; i++) {
      if (this.order[i] !== callId) {
        nextOrder.push(this.order[i]);
      }
    }
    this.order = nextOrder;
    const cancelErr: MeshCallError = MeshCallError.callCancelled("Call was cancelled before sending");
    let hadOpen: boolean = false;
    for (let i = 0; i < queue.length; i++) {
      if (queue[i].kind === "call.open") {
        hadOpen = true;
      }
      queue[i].fail(cancelErr);
    }
    return hadOpen;
  }

  public close(err: MeshCallError): void {
    if (this.closedError !== null) {
      return;
    }
    this.closedError = err;
    const failed: Array<PendingFrame> = [];
    for (let i = 0; i < this.controls.length; i++) {
      failed.push(this.controls[i]);
    }
    this.controls = [];
    for (let i = 0; i < this.order.length; i++) {
      const q: Array<PendingFrame> | undefined = this.calls.get(this.order[i]);
      if (q !== undefined) {
        for (let j = 0; j < q.length; j++) {
          failed.push(q[j]);
        }
      }
    }
    this.calls.clear();
    this.order = [];
    for (let i = 0; i < failed.length; i++) {
      failed[i].fail(err);
    }
  }

  private nextFrame(): PendingFrame | null {
    if (this.closedError !== null) {
      this.draining = false;
      return null;
    }
    if (this.controls.length > 0) {
      const item: PendingFrame | undefined = this.controls.shift();
      return item !== undefined ? item : null;
    }
    if (this.order.length === 0) {
      this.draining = false;
      return null;
    }
    let pos: number = 0;
    if (this.ordered) {
      let minSeq: number = Number.MAX_SAFE_INTEGER;
      for (let i = 0; i < this.order.length; i++) {
        const q: Array<PendingFrame> | undefined = this.calls.get(this.order[i]);
        if (q !== undefined && q.length > 0 && q[0].seq < minSeq) {
          minSeq = q[0].seq;
          pos = i;
        }
      }
    }
    const callId: string = this.order.splice(pos, 1)[0];
    const queue: Array<PendingFrame> | undefined = this.calls.get(callId);
    if (queue === undefined || queue.length === 0) {
      this.calls.delete(callId);
      return this.nextFrame();
    }
    const pending: PendingFrame = queue.shift() as PendingFrame;
    if (queue.length === 0) {
      this.calls.delete(callId);
    } else {
      this.order.push(callId);
    }
    return pending;
  }

  private async drain(): Promise<void> {
    while (true) {
      const pending: PendingFrame | null = this.nextFrame();
      if (pending === null) {
        return;
      }
      try {
        await this.socket.send(pending.text);
        pending.succeed();
      } catch (err) {
        const failure: MeshCallError = connectionError(err instanceof Error ? err : new Error(String(err)));
        pending.fail(failure);
        this.close(failure);
        this.socket.close(1000, "send failed");
        this.draining = false;
        return;
      }
    }
  }
}
