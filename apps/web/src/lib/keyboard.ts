// 焦点在 <video controls>、可编辑元素或滑块上时，方向键属于该元素（视频拖动进度，
// 文本移动光标，滑块调整数值），灯箱/列表不应截获。
export function isKeyboardOwnedTarget(target: EventTarget | null) {
  if (!(target instanceof Element)) return false;
  if (target instanceof HTMLMediaElement) return true;
  if (target instanceof HTMLInputElement || target instanceof HTMLTextAreaElement || target instanceof HTMLSelectElement) {
    return true;
  }
  if (target.getAttribute("role") === "slider") return true;
  const editable = target.closest("[contenteditable]");
  return editable !== null && editable.getAttribute("contenteditable") !== "false";
}
