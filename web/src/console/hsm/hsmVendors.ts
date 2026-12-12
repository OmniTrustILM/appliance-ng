import type { HsmProfile } from './hsmText';

export type NetworkVendor = 'softhsm' | 'utimaco' | 'nshield';
export type VendorFile = {
  /** The file name; for a prefixed file the pattern shown to the administrator. */
  name: string;
  /** Set when any name starting with it is taken; the file keeps the name it has. */
  prefix?: string;
  required: boolean;
  description: string;
};
export type VendorSetting = { key: string; label: string; required: boolean; placeholder?: string; hint: string };
export type VendorDefinition = { label: string; files: VendorFile[]; settings: VendorSetting[] };

/** What the appliance's vendor definitions require of a profile, mirrored here since the API does not expose them. */
export const vendorDefinitions: Record<'utimaco' | 'nshield', VendorDefinition> = {
  utimaco: {
    label: 'Utimaco',
    files: [{
      name: 'cs_pkcs11_R3.cfg',
      required: true,
      description: 'The PKCS#11 R3 library configuration: one [HSMCluster] block per slot, with Devices = <port>@<host>.',
    }],
    settings: [],
  },
  nshield: {
    label: 'nShield',
    files: [
      { name: 'world', required: true, description: 'The Security World file.' },
      { name: 'module_<ESN>', prefix: 'module_', required: true, description: 'The module file of the appliance, named after its ESN.' },
      { name: 'softcard_<hash>', prefix: 'softcard_', required: false, description: 'A softcard file, one per softcard the provider uses.' },
      { name: 'cardlist', required: false, description: 'The list of operator cards the client accepts.' },
    ],
    settings: [
      { key: 'host', label: 'Appliance host', required: true, hint: 'The DNS name or IPv4 address of the nShield appliance.' },
      { key: 'port', label: 'Appliance port', required: false, placeholder: '9004', hint: 'Leave empty for 9004.' },
      { key: 'esn', label: 'ESN', required: true, hint: 'The electronic serial number, such as 1234-5678-9ABC, in upper case.' },
      { key: 'knetiHash', label: 'KNETI hash', required: true, hint: 'The 40-digit hexadecimal hash of the appliance key.' },
    ],
  },
};

/** The vendors that run the customer's own image: they take an image, settings and files. */
export function isVendorProfile(vendor: HsmProfile['vendor']): vendor is 'utimaco' | 'nshield' {
  return vendor === 'utimaco' || vendor === 'nshield';
}

/** Whether a file of that name is the file spec describes. */
export function fileMatches(spec: VendorFile, name: string): boolean {
  return spec.prefix ? name.startsWith(spec.prefix) && name.length > spec.prefix.length : name === spec.name;
}

/** The file inputs a vendor offers and the key each takes: a prefixed file keeps its own name. */
export function fileKeys(spec: VendorFile, chosen: readonly File[]): string[] {
  return spec.prefix ? chosen.map((file) => file.name) : [spec.name];
}

/** The content of a file as base64, read in the browser. */
export async function encodeFile(file: File): Promise<string> {
  const bytes = new Uint8Array(await file.arrayBuffer());
  let binary = '';
  for (let i = 0; i < bytes.length; i += 0x8000) binary += String.fromCodePoint(...bytes.subarray(i, i + 0x8000));
  return btoa(binary);
}
