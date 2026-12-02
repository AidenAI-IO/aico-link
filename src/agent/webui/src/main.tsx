import { Provider } from "jotai";
import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { installLegacyBridge } from "./legacy";
import { agentWebStore } from "./state";
import { initializeTheme } from "./theme";
import { TopBar } from "./TopBar";

const target = document.getElementById("topbarRoot");
if (!target) throw new Error("Agent Web UI is missing #topbarRoot");

initializeTheme(agentWebStore);
installLegacyBridge(agentWebStore);

createRoot(target).render(
  <StrictMode>
    <Provider store={agentWebStore}>
      <TopBar />
    </Provider>
  </StrictMode>,
);
