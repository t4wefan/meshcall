import harmonyCryptoTest from "./HarmonyCrypto.test";
import harmonyLiveRpcTest from "./HarmonyLiveRpc.test";

export default function testsuite(): void {
  harmonyCryptoTest();
  harmonyLiveRpcTest();
}
