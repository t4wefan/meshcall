import { registerDefaultPlatform } from "./src/main/ets/Mesh";
import { HarmonyCrypto } from "./src/main/ets/platform/HarmonyCrypto";
import { createHarmonyWebSocketFactory } from "./src/main/ets/platform/HarmonyWebSocket";

registerDefaultPlatform(HarmonyCrypto.INSTANCE, createHarmonyWebSocketFactory());

export * from "./src/main/ets/core";
export { HarmonyCrypto } from "./src/main/ets/platform/HarmonyCrypto";
export { HarmonyWebSocket, createHarmonyWebSocketFactory } from "./src/main/ets/platform/HarmonyWebSocket";
