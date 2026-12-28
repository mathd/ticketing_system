import type { ClaimRefusal } from './customer-api';
import { UI_STRINGS, type Locale } from './locales';

/**
 * The message for the `?claim=` flag that the claim bridge puts on the ticket page. The map is
 * total over ClaimRefusal, so a new refusal without a message does not compile. The flag comes
 * from the URL: any other value gives no message.
 */
export function claimRefusalMessage(flag: string | null, locale: Locale): string | null {
  const t = UI_STRINGS[locale];
  const messages: Record<ClaimRefusal, string> = {
    refused: t.claimRefused,
    unavailable: t.claimUnavailable,
    throttled: t.tooManyAttempts,
  };
  return flag !== null && Object.hasOwn(messages, flag) ? messages[flag as ClaimRefusal] : null;
}
