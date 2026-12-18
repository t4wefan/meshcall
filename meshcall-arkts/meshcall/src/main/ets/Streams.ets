import { ClientCore, StreamState } from "./ClientCore";
import { decodeReceived, JsonCodec, JsonValue } from "./JsonValue";

/** Async pull-based source for client-stream calls (strict-ArkTS safe: no Symbol.asyncIterator). */
export interface ClientInputSource<T> {
  next(): Promise<T | null>;
}

/**
 * Server-to-client stream with consumer-driven backpressure.
 * Call `next()` in a loop until it returns `null`, or call `cancel()` early.
 */
export class ServerStream<T> {
  protected readonly core: ClientCore;
  protected readonly state: StreamState;
  private readonly codec: JsonCodec<T>;

  public constructor(core: ClientCore, state: StreamState, codec: JsonCodec<T>) {
    this.core = core;
    this.state = state;
    this.codec = codec;
  }

  /** Receives the next item, or `null` when the stream ends normally. */
  public async next(): Promise<T | null> {
    const raw: JsonValue | null = await this.core.nextStreamItem(this.state);
    if (raw === null) {
      return null;
    }
    try {
      return decodeReceived<T>(raw, this.codec, "invalid_output_item");
    } catch (err) {
      const error: Error = err instanceof Error ? err : new Error(String(err));
      this.core.abortStream(this.state, error, "invalid_output_item");
      throw error;
    }
  }

  /** Collects every remaining item into an array. */
  public async collect(): Promise<Array<T>> {
    const out: Array<T> = [];
    while (true) {
      const item: T | null = await this.next();
      if (item === null) {
        return out;
      }
      out.push(item);
    }
  }

  /** Iterates over remaining items; cancels the stream automatically if `fn` throws. */
  public async forEach(fn: (item: T) => void | Promise<void>): Promise<void> {
    try {
      while (true) {
        const item: T | null = await this.next();
        if (item === null) {
          return;
        }
        await fn(item);
      }
    } catch (err) {
      this.cancel();
      throw err instanceof Error ? err : new Error(String(err));
    }
  }

  /** Server trailers populated once the stream has ended. */
  public get trailers(): Map<string, string> {
    return this.state.trailers;
  }

  /** Cancels the stream and notifies the server; connection stays healthy. */
  public cancel(): void {
    this.core.cancelStream(this.state, "client_closed");
  }
}

/** Bidirectional stream: send input items while receiving output items. */
export class DuplexCall<In, Out> extends ServerStream<Out> {
  private readonly inputCodec: JsonCodec<In>;

  public constructor(
    core: ClientCore,
    state: StreamState,
    inputCodec: JsonCodec<In>,
    outputCodec: JsonCodec<Out>,
  ) {
    super(core, state, outputCodec);
    this.inputCodec = inputCodec;
  }

  /** Sends one input item, waiting for server credit if needed. */
  public async send(item: In): Promise<void> {
    const encoded: JsonValue = this.inputCodec.encode(item);
    await this.core.sendStreamInput(this.state, encoded);
  }

  /** Half-closes the client input direction so the server sees end-of-input. */
  public async closeSend(): Promise<void> {
    await this.core.closeStreamInput(this.state);
  }
}
