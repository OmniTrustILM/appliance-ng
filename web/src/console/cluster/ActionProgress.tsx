import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { actionDoneText, actionFailureText, actionStepText, actionVerbText } from './reasons';
import type { NodeAction } from './useCluster';

function Subject({ action }: Readonly<{ action: NodeAction }>) {
  return (
    <>
      {actionVerbText(action.action)}
      {action.node && <> <strong>{action.node}</strong></>}
    </>
  );
}

type ProgressProps = Readonly<{ action: NodeAction; onAddNode?: () => void }>;

/** The latest node action: the step that runs, why it failed, or that it is done; a replace offers Add node. */
export function ActionProgress({ action, onAddNode }: ProgressProps) {
  if (action.failure) {
    return (
      <Alert tone="error">
        <Subject action={action} /> failed while {actionStepText(action.step)}. {actionFailureText(action.failure)}
      </Alert>
    );
  }
  if (action.step === 'done') {
    return (
      <Alert tone="success">
        {action.node ? <><strong>{action.node}</strong> {actionDoneText(action.action)}.</> : 'The cluster is shut down.'}
        {onAddNode && <div className="mt-2"><Button variant="secondary" onClick={onAddNode}>Add node</Button></div>}
      </Alert>
    );
  }
  return <Alert tone="info" busy><Subject action={action} />: {actionStepText(action.step)}…</Alert>;
}
