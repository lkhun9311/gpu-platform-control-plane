// Money stays the decimal text the server sent, because a JavaScript number would round it.
function grouped(amount: string | null | undefined): string | undefined {
  const parts = /^(-?)(\d+)(\.\d+)?$/.exec(amount ?? "");
  return parts ? `${parts[1]}${(parts[2] ?? "").replace(/\B(?=(\d{3})+$)/g, ",")}${parts[3] ?? ""}` : undefined;
}

const say = (sign: string) => (amount: string | null | undefined) => {
  const text = grouped(amount);
  // An amount nobody has is a dash, because $0.00 would say that it was free.
  return text === undefined ? "—" : text.startsWith("-") ? `-${sign}${text.slice(1)}` : `${sign}${text}`;
};

export const fmtUsdText = say("$");
export const fmtKrwText = say("₩");
