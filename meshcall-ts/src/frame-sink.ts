import type { ResourceExhaustedError } from "./errors.js";
import type { Frame } from "./protocol.js";

/** Largest encoded frame, sent or received, unless configured smaller; also the Router's ceiling. */
export const DEFAULT_MAX_FRAME_SIZE = 64 * 1024 * 1024;

/** Whether `error` is a frame a writer did not send because it was over the size limit. */
export function isFrameTooLarge(error: unknown): error is ResourceExhaustedError {
  return (
    error instanceof Error &&
    error.name === "ResourceExhaustedError" &&
    (error as ResourceExhaustedError).details?.reason === "frame_too_large"
  );
}

export interface FrameSink {
  send(frame: Frame): Promise<void>;
  close(error?: Error): void;
  readonly gone: Promise<void>;
}

export interface ClosableSocket {
  close(code?: number, reason?: string): void;
  terminate?(): void;
  once?(event: "close", listener: () => void): unknown;
  addEventListener?(event: "close", listener: () => void, options?: { once?: boolean }): void;
}

export function randomId(): string {
  const c = (globalThis as { crypto?: { randomUUID?: () => string } }).crypto;
  if (c?.randomUUID !== undefined) return c.randomUUID().replaceAll("-", "");
  return Array.from({ length: 32 }, () => Math.floor(Math.random() * 16).toString(16)).join("");
}
