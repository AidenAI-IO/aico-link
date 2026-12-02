import { createPortal } from "react-dom";
import { ActivityLayer } from "./ActivityLayer";
import { Composer } from "./Composer";
import { TopBar } from "./TopBar";
import { ResourcesPanel } from "./resources/ResourcesPanel";

export interface AppTargets {
  activity: HTMLElement;
  composer: HTMLElement;
  resources: HTMLElement;
  topbar: HTMLElement;
}

export function App({ targets }: { targets: AppTargets }) {
  return (
    <>
      {createPortal(<TopBar />, targets.topbar)}
      {createPortal(<ActivityLayer />, targets.activity)}
      {createPortal(<Composer />, targets.composer)}
      {createPortal(<ResourcesPanel />, targets.resources)}
    </>
  );
}
