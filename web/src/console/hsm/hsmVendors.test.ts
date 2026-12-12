import { describe, expect, it } from 'vitest';
import golden from './vendors.golden.json';
import { vendorDefinitions } from './hsmVendors';

describe('vendorDefinitions', () => {
  it('mirrors the files and settings of the appliance vendor table', () => {
    const mirrored = Object.fromEntries(
      Object.entries(vendorDefinitions).map(([name, vendor]) => [
        name,
        {
          files: vendor.files.map(({ name, prefix, required }) => ({ name, ...(prefix && { prefix }), required })),
          settings: vendor.settings.map(({ key, required }) => ({ key, required })),
        },
      ]),
    );
    expect(mirrored).toEqual(golden);
  });
});
