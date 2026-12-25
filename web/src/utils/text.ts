// nowrap keeps a short title on one line: CosInlineNotification lets its
// title shrink and wrap when the text beside it is long.
export const nowrap = (s: string): string => s.replace(/ /g, '\u00a0')
