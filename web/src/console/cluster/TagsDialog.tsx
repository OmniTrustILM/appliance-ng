import { useState, type SubmitEvent } from 'react';
import { api } from '../../api/client';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { Dialog } from '../../components/Dialog';
import { Field } from '../../components/Field';
import { attempt, unreachable } from '../../setup/failure';
import { splitList } from '../../setup/validate';
import type { ClusterNode } from './useCluster';

type Props = Readonly<{ node: ClusterNode; onSaved: () => void; onClose: () => void }>;

/** Edits the tags of a node, which place connectors on it; the appliance moves the connectors a change concerns. */
export function TagsDialog({ node, onSaved, onClose }: Props) {
  const [tags, setTags] = useState(node.tags.join(', '));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();

  async function save(event: SubmitEvent) {
    event.preventDefault();
    setBusy(true);
    setError(undefined);
    const result = await attempt(() => api.PUT('/cluster/nodes/{name}/tags', {
      params: { path: { name: node.hostName } }, body: { tags: splitList(tags) },
    }));
    setBusy(false);
    if (!result) return setError(unreachable);
    if (!result.response.ok) return setError(result.error?.message ?? 'The appliance could not process the request.');
    onSaved();
    onClose();
  }

  function cancel() {
    if (!busy) onClose();
  }

  return (
    <Dialog title={`Tags of ${node.hostName}`} onCancel={cancel}>
      <form onSubmit={(event) => void save(event)} noValidate>
        {error && <Alert tone="error">{error}</Alert>}
        <Field label="Tags" name="tags" value={tags} autoComplete="off" spellCheck={false} onChange={(e) => setTags(e.target.value)}
          hint="Short names that place connectors on the node, separated by commas. Connectors that need a tag the node loses move to another node with it." />
        <div className="flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
          <Button variant="secondary" onClick={cancel} disabled={busy}>Cancel</Button>
          <Button type="submit" busy={busy}>Save</Button>
        </div>
      </form>
    </Dialog>
  );
}
