import { useCallback, useEffect, useRef } from 'react';
import type { PointerEvent, RefObject, TransitionEvent } from 'react';

const interactive =
  'input,textarea,select,button,a,label,summary,[role="button"],[role="option"],[role="switch"],[contenteditable="true"]';

/** Let form sheets follow a downward drag without stealing controls or scrolling. */
export function useSheetDrag(
  panel: RefObject<HTMLDivElement | null>,
  enabled: boolean,
  onClose: () => void,
) {
  const drag = useRef<{
    id: number;
    pointerType: string;
    x: number;
    y: number;
    offset: number;
    active: boolean;
    header: boolean;
  } | null>(null);
  const closing = useRef(false);
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const current = useRef({ enabled, onClose });
  current.current = { enabled, onClose };
  const reset = useCallback(() => {
    const pointer = drag.current;
    drag.current = null;
    closing.current = false;
    clearTimeout(timer.current);
    timer.current = undefined;
    const node = panel.current;
    if (!node) return;
    node.style.transition = '';
    node.style.transform = '';
    if (pointer && node.hasPointerCapture?.(pointer.id)) node.releasePointerCapture(pointer.id);
  }, [panel]);
  useEffect(() => {
    if (!enabled) reset();
    return reset;
  }, [enabled, reset]);

  function finishClose() {
    if (!closing.current) return;
    reset();
    if (current.current.enabled) current.current.onClose();
  }
  function cancel(event: PointerEvent<HTMLDivElement>) {
    if (drag.current?.id === event.pointerId) reset();
  }
  return {
    onPointerDown(event: PointerEvent<HTMLDivElement>) {
      if (
        !current.current.enabled ||
        closing.current ||
        drag.current ||
        event.button !== 0 ||
        event.isPrimary === false ||
        !(event.target instanceof Element) ||
        event.target.closest('.ds-sheet__panel') !== event.currentTarget ||
        event.target.closest(interactive)
      )
        return;
      const header = !!event.target.closest('.ds-sheet__grabber,.ds-sheet__header');
      if (!header && event.currentTarget.scrollTop > 0) return;
      drag.current = {
        id: event.pointerId,
        pointerType: event.pointerType,
        x: event.clientX,
        y: event.clientY,
        offset: 0,
        active: false,
        header,
      };
    },
    onPointerMove(event: PointerEvent<HTMLDivElement>) {
      const pointer = drag.current;
      if (!pointer || pointer.id !== event.pointerId) return;
      if (pointer.pointerType === 'mouse' && (event.buttons & 1) === 0) {
        reset();
        return;
      }
      if (!current.current.enabled || (!pointer.header && event.currentTarget.scrollTop > 0)) {
        reset();
        return;
      }
      const dx = event.clientX - pointer.x;
      const dy = event.clientY - pointer.y;
      if (!pointer.active) {
        if (Math.abs(dx) > 4 && Math.abs(dx) > Math.abs(dy)) {
          reset();
          return;
        }
        if (dy <= 4) return;
        pointer.active = true;
        event.currentTarget.style.transition = 'none';
        // Delay capture until a drag starts so ordinary taps keep their target.
        event.currentTarget.setPointerCapture?.(event.pointerId);
      }
      pointer.offset = Math.max(0, dy);
      event.currentTarget.style.transform = `translateY(${pointer.offset}px)`;
    },
    onPointerUp(event: PointerEvent<HTMLDivElement>) {
      const pointer = drag.current;
      if (!pointer || pointer.id !== event.pointerId) return;
      const dismiss =
        pointer.active &&
        current.current.enabled &&
        pointer.offset > Math.max(80, event.currentTarget.offsetHeight * 0.28);
      reset();
      if (!dismiss) return;
      closing.current = true;
      event.currentTarget.style.transform = 'translateY(100%)';
      // A removed transition or background tab must not leave the sheet stuck.
      timer.current = setTimeout(finishClose, 400);
    },
    onPointerCancel: cancel,
    onLostPointerCapture(event: PointerEvent<HTMLDivElement>) {
      if (event.target === event.currentTarget) cancel(event);
    },
    onTransitionEnd(event: TransitionEvent<HTMLDivElement>) {
      if (event.target === event.currentTarget && event.propertyName === 'transform') finishClose();
    },
  };
}
