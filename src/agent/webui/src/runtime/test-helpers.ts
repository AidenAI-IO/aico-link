import { vi } from "vitest";
import type { RuntimeActions } from "./state";

export function mockActions() {
  return {
    send: vi.fn<RuntimeActions["send"]>().mockResolvedValue(undefined),
    stopRun: vi.fn<RuntimeActions["stopRun"]>().mockResolvedValue(undefined),
    cancelSteer: vi
      .fn<RuntimeActions["cancelSteer"]>()
      .mockResolvedValue(undefined),
    clear: vi.fn<RuntimeActions["clear"]>().mockResolvedValue(undefined),
    startVoice: vi
      .fn<RuntimeActions["startVoice"]>()
      .mockResolvedValue(undefined),
    endVoice: vi.fn<RuntimeActions["endVoice"]>().mockResolvedValue(undefined),
    toggleMute: vi
      .fn<RuntimeActions["toggleMute"]>()
      .mockResolvedValue(undefined),
    toggleSpeaker: vi
      .fn<RuntimeActions["toggleSpeaker"]>()
      .mockResolvedValue(undefined),
  };
}
