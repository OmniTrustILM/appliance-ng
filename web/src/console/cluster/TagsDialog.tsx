import { useState, type SubmitEvent } from 'react';
import { api } from '../../api/client';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { ChoiceField } from '../../components/ChoiceField';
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
  // The SoftHSM test tokens the change may move, named by the appliance; their keys are lost once confirmed.
  const [keyLoss, setKeyLoss] = useState<string>();
  const [confirmed, setConfirmed] = useState(false);

  async function save(event: SubmitEvent) {
    event.preventDefault();
    setBusy(true);
    setError(undefined);
    const result = await attempt(() => api.PUT('/cluster/nodes/{name}/tags', {
      params: { path: { name: node.hostName } }, body: { tags: splitList(tags), confirmHsmKeyLoss: confirmed || undefined },
    }));
    setBusy(false);
    if (!result) return setError(unreachable);
    if (result.error?.field === 'confirmHsmKeyLoss') return setKeyLoss(result.error.message);
    if (!result.response.ok) return setError(result.error?.message ?? 'The appliance could not process the request.');
    onSaved();
    onClose();
  }

  // A warning and its acknowledgement hold only for the tags they were given for.
  function editTags(value: string) {
    setTags(value);
    setKeyLoss(undefined);
    setConfirmed(false);
  }

  function cancel() {
    if (!busy) onClose();
  }

  return (
    <Dialog title={`Tags of ${node.hostName}`} onCancel={cancel}>
      <form onSubmit={(event) => void save(event)} noValidate>
        {error && <Alert tone="error">{error}</Alert>}
        <Field label="Tags" name="tags" value={tags} autoComplete="off" spellCheck={false} disabled={busy} onChange={(e) => editTags(e.target.value)}
          hint="Short names that place connectors on the node, separated by commas. Connectors that need a tag the node loses move to another node with it." />
        {keyLoss && (
          <>
            <Alert tone="warning">{keyLoss}</Alert>
            <ChoiceField type="checkbox" label="Delete the test tokens' keys" checked={confirmed}
              onChange={(event) => setConfirmed(event.target.checked)} />
          </>
        )}
        <div className="flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
          <Button variant="secondary" onClick={cancel} disabled={busy}>Cancel</Button>
          <Button type="submit" busy={busy} disabled={keyLoss !== undefined && !confirmed}>Save</Button>
        </div>
      </form>
    </Dialog>
  );
}
