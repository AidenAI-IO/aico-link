import { Provider } from "jotai";
import { StrictMode } from "react";
import { flushSync } from "react-dom";
import { createRoot } from "react-dom/client";
import { App } from "./App";
import { createApplication } from "./runtime/application";
import { agentWebStore } from "./state";
import { initializeTheme } from "./theme";
import { Diagnostics } from "./diagnostics/Diagnostics";

function requireTarget(id: string): HTMLElement {
  const target = document.getElementById(id);
  if (!target) throw new Error(`Agent Web UI is missing #${id}`);
  return target;
}

const page = document.body.dataset.page;
const runtimeTarget = requireTarget(page ? "toolsRoot" : "reactRuntimeRoot");
const root = createRoot(runtimeTarget);
let stopTheme = initializeTheme(agentWebStore);

if (page) {
  root.render(
    <StrictMode>
      <Provider store={agentWebStore}>
        <Diagnostics page={page} />
      </Provider>
    </StrictMode>,
  );
  window.addEventListener("pagehide", (event) => {
    stopTheme();
    if (!event.persisted) root.unmount();
  });
  window.addEventListener("pageshow", (event) => {
    if (event.persisted) stopTheme = initializeTheme(agentWebStore);
  });
} else startChat();

function startChat() {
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

  let application = createApplication(agentWebStore);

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
}
