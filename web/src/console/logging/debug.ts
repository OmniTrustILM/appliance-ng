import type { components } from '../../api/schema';

type Name = components['schemas']['DebugComponentName'];

/** The names of the components that can log at debug level, as the console shows them. */
export const componentLabels: Record<Name, string> = { manager: 'Appliance manager', ilm: 'ILM', keycloak: 'Keycloak' };

/** The time of day of an ISO time, in the browser's time zone. */
export function timeOfDay(iso: string) {
  return new Date(iso).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
}
