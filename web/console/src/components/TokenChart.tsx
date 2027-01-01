import type { TenantUsage } from "../api/types";
import { fmtInt } from "./common";
import { StackRows } from "./StackRows";

// TokenChart draws the tokens of each tenant as one bar, made of its input and its output tokens.
export function TokenChart({ tenants }: { tenants: TenantUsage[] }) {
  return (
    <StackRows
      label="Tokens per tenant"
      axis="Tokens in window"
      rows={tenants.map((t) => ({
        name: t.tenant,
        parts: [
          { name: "Input tokens", colour: "part-1", value: t.inputTokens },
          { name: "Output tokens", colour: "part-2", value: t.outputTokens },
        ],
        text: `${fmtInt(t.inputTokens)} input, ${fmtInt(t.outputTokens)} output`,
      }))}
    />
  );
}
