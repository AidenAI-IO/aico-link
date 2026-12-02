import { Provider } from "jotai";
import { StrictMode } from "react";
import { flushSync } from "react-dom";
import { createRoot } from "react-dom/client";
import { App } from "./App";
import { installLegacyBridge } from "./legacy";
import { agentWebStore } from "./state";
import { initializeTheme } from "./theme";

function requireTarget(id: string): HTMLElement {
  const target = document.getElementById(id);
  if (!target) throw new Error(`Agent Web UI is missing #${id}`);
  return target;
}

const runtimeTarget = requireTarget("reactRuntimeRoot");
const targets = {
  activity: requireTarget("activityRoot"),
  composer: requireTarget("composerRoot"),
  topbar: requireTarget("topbarRoot"),
};

initializeTheme(agentWebStore);
installLegacyBridge(agentWebStore);

flushSync(() => {
  createRoot(runtimeTarget).render(
    <StrictMode>
      <Provider store={agentWebStore}>
        <App targets={targets} />
      </Provider>
    </StrictMode>,
  );
});
