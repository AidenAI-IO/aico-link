import { createPortal } from "react-dom";
import { ActivityLayer } from "./ActivityLayer";
import { Composer } from "./Composer";
import { TopBar } from "./TopBar";
import { ResourcesPanel } from "./resources/ResourcesPanel";
import { DevicePanel } from "./inspector/DevicePanel";
import { CoreServicesPanel } from "./inspector/CoreServicesPanel";
import {
  Conversation,
  ConversationStateModal,
} from "./conversation/Conversation";

export interface AppTargets {
  activity: HTMLElement;
  composer: HTMLElement;
  resources: HTMLElement;
  topbar: HTMLElement;
  conversation: HTMLElement;
  state: HTMLElement;
  device: HTMLElement;
  services: HTMLElement;
}

export function App({ targets }: { targets: AppTargets }) {
  return (
    <>
      {createPortal(<TopBar />, targets.topbar)}
      {createPortal(<ActivityLayer />, targets.activity)}
      {createPortal(<Composer />, targets.composer)}
      {createPortal(<ResourcesPanel />, targets.resources)}
      {createPortal(<Conversation />, targets.conversation)}
      {createPortal(<ConversationStateModal />, targets.state)}
      {createPortal(<DevicePanel />, targets.device)}
      {createPortal(<CoreServicesPanel />, targets.services)}
    </>
  );
}
