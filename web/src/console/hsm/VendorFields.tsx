import { useId } from 'react';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { Field } from '../../components/Field';
import type { HsmProfile } from './hsmText';
import { vendorDefinitions } from './hsmVendors';

export type ChosenFiles = Record<string, File[]>;

type VendorFieldsProps = Readonly<{
  vendor: 'utimaco' | 'nshield';
  image: string;
  settings: Record<string, string>;
  chosen: ChosenFiles;
  stored?: NonNullable<HsmProfile['files']>;
  /** The names of the stored files to remove. */
  removed: readonly string[];
  onRemove: (name: string, remove: boolean) => void;
  onImage: (image: string) => void;
  onSetting: (key: string, value: string) => void;
  onFiles: (name: string, files: File[]) => void;
}>;

const size = (bytes: number) => (bytes < 1024 ? `${bytes} bytes` : `${Math.ceil(bytes / 1024)} KiB`);

/** The image, settings and files of a Utimaco or nShield profile; the content of a file is never shown. */
export function VendorFields({ vendor, image, settings, chosen, stored, removed, onRemove, onImage, onSetting, onFiles }: VendorFieldsProps) {
  const filesId = useId();
  const definition = vendorDefinitions[vendor];
  return (
    <>
      <Field label="Vendor image" name="image" value={image} onChange={(event) => onImage(event.target.value)}
        autoComplete="off" spellCheck={false}
        hint="Your finalized image with the vendor's client software, named by digest, such as registry.example.com/hsm/client@sha256:… . Add its registry on the Registries page so the nodes can pull it." />
      {definition.settings.map((setting) => (
        <Field key={setting.key} label={setting.label} name={setting.key} value={settings[setting.key] ?? ''}
          placeholder={setting.placeholder} onChange={(event) => onSetting(setting.key, event.target.value)}
          autoComplete="off" spellCheck={false} hint={setting.hint} />
      ))}
      <fieldset className="mb-[18px] border-0 p-0">
        <legend className="mb-1.5 text-sm font-medium">{definition.label} files</legend>
        <p className="mb-2 text-[13px] text-content-subtle">
          The files are stored on the appliance and included in backups. They are read in your browser and never shown again.
          A chosen file is added to the stored files and replaces a stored file of the same name.
        </p>
        {stored && stored.length > 0 && (
          <ul className="mb-2 list-none p-0 text-[13px] text-content-muted" aria-label="Stored files">
            {stored.map((file) => {
              const remove = !removed.includes(file.name);
              return (
                <li key={file.name} className="flex items-center gap-2">
                  <span className={remove ? undefined : 'line-through'}>{`${file.name} (${size(file.size)})`}</span>
                  <Button variant="ghost" className="h-8 px-2" aria-label={`${remove ? 'Remove' : 'Keep'} ${file.name}`}
                    onClick={() => onRemove(file.name, remove)}>{remove ? 'Remove' : 'Keep'}</Button>
                </li>
              );
            })}
          </ul>
        )}
        <ul className="m-0 list-none p-0">
          {definition.files.map((spec) => {
            const id = `${filesId}-${spec.name}`;
            return (
              <li key={spec.name} className="mb-3">
                <label htmlFor={id} className="block text-sm font-medium">{spec.name}{spec.required ? '' : ' (optional)'}</label>
                <p className="m-0 text-[13px] text-content-subtle">{spec.description}</p>
                <input id={id} type="file" multiple={Boolean(spec.prefix)} className="mt-1 block text-sm"
                  onChange={(event) => onFiles(spec.name, [...(event.currentTarget.files ?? [])])} />
                {chosen[spec.name]?.length ? <p className="m-0 text-[13px] text-content-muted">{chosen[spec.name].map((f) => f.name).join(', ')}</p> : null}
              </li>
            );
          })}
        </ul>
      </fieldset>
      {vendor === 'nshield' && (
        <Alert tone="info">
          The key data of an nShield profile stays on the node and is not in backups.
        </Alert>
      )}
    </>
  );
}
