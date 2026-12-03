import { Provider } from "jotai";
import { StrictMode } from "react";
import { flushSync } from "react-dom";
import { createRoot } from "react-dom/client";
import { App } from "./App";
import { createApplication } from "./runtime/application";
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
  resources: requireTarget("resourcesRoot"),
  topbar: requireTarget("topbarRoot"),
  conversation: requireTarget("conversation"),
  state: requireTarget("conversationStateRoot"),
  device: requireTarget("deviceRoot"),
  services: requireTarget("coreServicesRoot"),
  workspace: requireTarget("workspaceInspectorRoot"),
};

let stopTheme = initializeTheme(agentWebStore);
let application = createApplication(agentWebStore);
const root = createRoot(runtimeTarget);

flushSync(() => {
  root.render(
    <StrictMode>
      <Provider store={agentWebStore}>
        <App targets={targets} />
      </Provider>
    </StrictMode>,
  );
});

application.start();
window.addEventListener("pagehide", (event) => {
  application.dispose();
  stopTheme();
  if (!event.persisted) root.unmount();
});
window.addEventListener("pageshow", (event) => {
  if (event.persisted) {
    stopTheme = initializeTheme(agentWebStore);
    application = createApplication(agentWebStore);
    application.start();
  }
});
