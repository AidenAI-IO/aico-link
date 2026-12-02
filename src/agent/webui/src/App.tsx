import { createPortal } from "react-dom";
import { ActivityLayer } from "./ActivityLayer";
import { Composer } from "./Composer";
import { TopBar } from "./TopBar";
import { ResourcesPanel } from "./resources/ResourcesPanel";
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
    </>
  );
}
