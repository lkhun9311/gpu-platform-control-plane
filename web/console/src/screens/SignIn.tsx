import type { ReactNode } from "react";
import { Icon } from "../components/common";
import { LOGIN_PATH } from "../api/session";

function Gate({ title, children }: { title: string; children: ReactNode }) {
  return (
    <main className="gate">
      <section className="panel gate-card" aria-labelledby="gate-h">
        <p className="product">
          GPU platform
          <span>operations console</span>
        </p>
        <h2 id="gate-h" className="headline">
          {title}
        </h2>
        {children}
      </section>
    </main>
  );
}

// expired says that this page was signed in and its session ended by itself, which is not the same as never having signed in.
export function SignedOut({ expired }: { expired: boolean }) {
  return (
    <Gate title={expired ? "Your session has ended" : "Sign in to the console"}>
      {expired && <p>A session lasts about an hour. What was on this page is gone. Nothing else was changed.</p>}
      <p>You see the tenant your account belongs to. Platform administrators see every tenant.</p>
      <a className="btn" href={LOGIN_PATH}>
        Sign in with Google
      </a>
    </Gate>
  );
}

// NoAccess shows the account's own subject, because an administrator needs exactly that to map it and the control API never logs it.
export function NoAccess({ subject, onSignOut }: { subject: string; onSignOut: () => void }) {
  return (
    <Gate title="This account has no access">
      <p>You are signed in, but nobody has given this account a tenant. No data was loaded.</p>
      <p>Send this account ID to a platform administrator to ask for access:</p>
      <p className="mono">{subject}</p>
      <div className="gate-actions">
        <a className="btn" href={LOGIN_PATH}>
          Use another account
        </a>
        <button type="button" className="btn btn-quiet" onClick={onSignOut}>
          Sign out
        </button>
      </div>
    </Gate>
  );
}

export function SignInDisabled() {
  return (
    <Gate title="Sign-in is not configured">
      <p>
        <Icon name="info" /> This console shows no data until an operator configures Google sign-in on its server
        (<span className="mono">--sign-in=google</span>).
      </p>
    </Gate>
  );
}
