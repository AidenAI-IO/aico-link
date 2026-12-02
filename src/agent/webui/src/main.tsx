import { Provider } from "jotai";
import { StrictMode } from "react";
import { flushSync } from "react-dom";
import { createRoot } from "react-dom/client";
import { ActivityLayer } from "./ActivityLayer";
import { Composer } from "./Composer";
import { installLegacyBridge } from "./legacy";
import { agentWebStore } from "./state";
import { initializeTheme } from "./theme";
import { TopBar } from "./TopBar";

const target = document.getElementById("topbarRoot");
if (!target) throw new Error("Agent Web UI is missing #topbarRoot");
const composerTarget = document.getElementById("composerRoot");
if (!composerTarget) throw new Error("Agent Web UI is missing #composerRoot");
const activityTarget = document.getElementById("activityRoot");
if (!activityTarget) throw new Error("Agent Web UI is missing #activityRoot");

initializeTheme(agentWebStore);
installLegacyBridge(agentWebStore);

flushSync(() => {
  createRoot(target).render(
    <StrictMode>
      <Provider store={agentWebStore}>
        <TopBar />
      </Provider>
    </StrictMode>,
  );
  createRoot(composerTarget).render(
    <StrictMode>
      <Provider store={agentWebStore}>
        <Composer />
      </Provider>
    </StrictMode>,
  );
  createRoot(activityTarget).render(
    <StrictMode>
      <Provider store={agentWebStore}>
        <ActivityLayer />
      </Provider>
    </StrictMode>,
  );
});
