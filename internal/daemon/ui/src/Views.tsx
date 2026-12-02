import { Badge, Button, Card, Heading, Input, Switch, Text } from '@fluxui-dev/react';
import { useEffect, useState, type ReactNode } from 'react';
import {
  clearDumps, clearLog, clearMail, deleteDump, deleteMail, dumpList, logRaw, logSources,
  mailDetail, mailList, queueWorkers, saveQueueSettings, startQueue, stopQueue,
  type MailDetail, type QueueSettings, type QueueWorker, type View,
} from './lib/api';

export type PanelProps = {
  id: string;
  token: string;
  revision: number;
  fail: (err: unknown) => void;
  refresh: () => void;
  navigate: (view: View, id?: string) => void;
};

function useList<T>(load: () => Promise<T[]>, {revision, fail}: PanelProps) {
  const [items, setItems] = useState<T[]>([]);
  useEffect(() => {
    let active = true;
    void load().then(value => { if (active) setItems(value ?? []); }).catch(err => { if (active) fail(err); });
    return () => { active = false; };
  }, [load, revision]);
  return items;
}

function run(props: PanelProps, action: () => Promise<unknown>, message?: string) {
  if (!props.token || (message && !confirm(message))) return;
  void action().then(props.refresh).catch(props.fail);
}

function Layout({title, actions, list, children}: {title: string, actions?: ReactNode, list: ReactNode, children: ReactNode}) {
  return <section>
    <div className="mb-3 flex flex-wrap items-center justify-between gap-3">
      <Heading level={2} size="lg">{title}</Heading><div className="flex flex-wrap items-center gap-2">{actions}</div>
    </div>
    <div className="grid items-start gap-4 md:grid-cols-[minmax(14rem,22rem)_minmax(0,1fr)]">
      <div className="grid gap-1 md:max-h-[75vh] md:overflow-auto" aria-label={`${title} list`}>{list}</div>
      <Card variant="outline" className="min-w-0">{children}</Card>
    </div>
  </section>;
}

function ListItem({title, note, active, onClick}: {title: string, note?: string, active: boolean, onClick: () => void}) {
  return <Button className="h-auto w-full justify-start whitespace-normal py-2 text-left" variant={active ? 'filled' : 'ghost'} aria-pressed={active} onClick={onClick}>
    <span className="grid gap-0.5 truncate"><strong className="truncate font-medium">{title}</strong>
      {note && <span className="truncate text-xs text-zinc-500 dark:text-zinc-400">{note}</span>}
    </span>
  </Button>;
}

function Raw({children}: {children: string}) {
  return <pre className="max-h-[63vh] overflow-auto whitespace-pre-wrap break-words rounded-lg bg-zinc-100 p-3 text-xs dark:bg-zinc-900">{children}</pre>;
}

export function Mail(props: PanelProps) {
  const items = useList(mailList, props);
  const selected = items.find(row => String(row.id) === props.id) ?? items[0];
  const [message, setMessage] = useState<MailDetail>();
  const [mode, setMode] = useState<'html' | 'text' | 'raw'>('html');
  const id = selected?.id;
  useEffect(() => {
    if (id === undefined) return;
    let active = true;
    void mailDetail(id).then(value => { if (active) setMessage(value); }).catch(err => { if (active) props.fail(err); });
    return () => { active = false; };
  }, [id, props.revision]);

  return <Layout title="Captured mail" actions={<Button variant="danger" size="sm" disabled={!props.token || !items.length} onClick={() => run(props, () => clearMail(props.token), 'Clear captured mail?')}>Clear mail</Button>}
    list={items.length ? items.map(row => <ListItem key={row.id} title={row.subject || '(No subject)'} note={`${row.sender} · ${row.received_at}`} active={selected?.id === row.id} onClick={() => props.navigate('mail', String(row.id))} />) : <Text>No captured mail.</Text>}>
    {message && message.id === id ? <div className="space-y-4">
      <Heading level={3} size="xl">{message.subject || '(No subject)'}</Heading>
      <Text size="sm">From {message.sender || 'unknown'} · To {message.recipients || 'unknown'}</Text>
      {message.reply_to && <Text size="sm">Reply to {message.reply_to}</Text>}
      <div className="flex flex-wrap gap-2">
        {(['html', 'text', 'raw'] as const).map(value => <Button size="sm" key={value} variant={mode === value ? 'filled' : 'ghost'} aria-pressed={mode === value} onClick={() => setMode(value)}>{value.toUpperCase()}</Button>)}
        <Button size="sm" variant="danger" disabled={!props.token} onClick={() => run(props, () => deleteMail(message.id, props.token), 'Delete this message?')}>Delete</Button>
      </div>
      {!!message.attachments?.length && <ul className="flex flex-wrap gap-3 text-sm">{message.attachments.map(item => <li key={item.id}><a className="underline" href={item.url} download>{item.filename || `attachment-${item.id}`}</a></li>)}</ul>}
      {mode === 'html' && message.has_html ? <iframe className="h-[55vh] w-full rounded-lg bg-white" title="Mail HTML preview" sandbox="" src={`/mail/${message.id}/html`} /> :
        <Raw>{(mode === 'raw' ? message.raw_mime : message.text_body) || 'No body in this format.'}</Raw>}
    </div> : <Text>{id === undefined ? 'Mail sent to the local SMTP service will appear here.' : 'Loading message…'}</Text>}
  </Layout>;
}

export function Dumps(props: PanelProps & {autoClear: boolean, setAutoClear: (value: boolean) => void}) {
  const items = useList(dumpList, props);
  const selected = items.find(row => String(row.id) === props.id) ?? items[0];
  return <Layout title="Debug dumps" actions={<>
    <Switch label="Auto-clear older dumps" checked={props.autoClear} onCheckedChange={props.setAutoClear} />
    <Button size="sm" variant="danger" disabled={!props.token || !items.length} onClick={() => run(props, () => clearDumps(props.token), 'Clear captured dumps?')}>Clear dumps</Button>
    </>} list={items.length ? items.map(row => <ListItem key={row.id} title={row.project_name || 'Unknown project'} note={row.file || row.uri || row.command || row.sapi} active={selected?.id === row.id}
      onClick={() => props.navigate('dumps', String(row.id))} />) : <Text>No captured dumps.</Text>}>
    {selected ? <div className="space-y-3">
      <div className="flex flex-wrap justify-between gap-2"><Heading level={3}>{selected.project_name || 'Unknown project'}</Heading>
        <Button size="sm" variant="danger" disabled={!props.token} onClick={() => run(props, () => deleteDump(selected.id, props.token), 'Delete this dump?')}>Delete</Button></div>
      <Text size="sm">{selected.sapi} · {selected.file || selected.uri || selected.command} · {selected.captured_at}</Text>
      <iframe className="h-[56vh] w-full rounded-lg bg-white" title="Debug dump preview" sandbox="" srcDoc={selected.html} />
    </div> : <Text>Waiting for application dumps.</Text>}
  </Layout>;
}

export function Logs(props: PanelProps) {
  const items = useList(logSources, props);
  const [sourceFilter, setSourceFilter] = useState('');
  const [lineFilter, setLineFilter] = useState('');
  const [kind, setKind] = useState('');
  const [project, setProject] = useState('');
  const visible = items.filter(row => (!kind || row.kind === kind) && (!project || row.project_name === project) && `${row.label} ${row.project_name}`.toLowerCase().includes(sourceFilter.toLowerCase()));
  const selected = visible.find(row => row.id === props.id) ?? visible[0];
  const [raw, setRaw] = useState({id: '', body: ''});
  const id = selected?.id;
  useEffect(() => {
    if (!id) return;
    let active = true;
    void logRaw(encodeURIComponent(id)).then(body => { if (active) setRaw({id, body}); }).catch(err => { if (active) props.fail(err); });
    return () => { active = false; };
  }, [id, props.revision]);
  const content = raw.id === id ? raw.body : '';
  const lines = lineFilter ? content.split('\n').filter(line => line.toLowerCase().includes(lineFilter.toLowerCase())).join('\n') : content;
  const selectorClass = 'min-w-0 rounded-md border border-zinc-300 px-2 py-1 text-sm dark:border-zinc-700';
  return <Layout title="Logs" actions={selected && <Button size="sm" href={`/logs/${encodeURIComponent(selected.id)}/raw`} target="_blank">Open raw log</Button>}
    list={<>
      <Input size="sm" aria-label="Filter log sources" placeholder="Filter sources" value={sourceFilter} onChange={event => setSourceFilter(event.currentTarget.value)} />
      <div className="grid grid-cols-2 gap-1">
        <select className={selectorClass} aria-label="Log kind" value={kind} onChange={event => setKind(event.currentTarget.value)}><option value="">All kinds</option>{[...new Set(items.map(item => item.kind))].sort().map(key => <option key={key}>{key}</option>)}</select>
        <select className={selectorClass} aria-label="Log project" value={project} onChange={event => setProject(event.currentTarget.value)}><option value="">All projects</option>{[...new Set(items.map(item => item.project_name))].filter(Boolean).sort().map(key => <option key={key}>{key}</option>)}</select>
      </div>
      {visible.length ? visible.map(row => <ListItem key={row.id} title={row.label} note={[row.kind, row.project_name].filter(Boolean).join(' · ')} active={row.id === id} onClick={() => props.navigate('logs', row.id)} />) : <Text>No matching log sources.</Text>}
    </>}>
    {selected ? <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2"><Heading level={3}>{selected.label}</Heading>
        <Button size="sm" variant="danger" disabled={!props.token} onClick={() => run(props, () => clearLog(encodeURIComponent(selected.id), props.token), 'Clear this log?')}>Clear log</Button></div>
      <Input size="sm" aria-label="Filter log lines" placeholder="Filter log lines" value={lineFilter} onChange={event => setLineFilter(event.currentTarget.value)} />
      <Raw>{raw.id !== id ? 'Loading log…' : lines || (lineFilter ? 'No matching lines.' : 'Log is empty.')}</Raw>
    </div> : <Text>Select a log source.</Text>}
  </Layout>;
}

const textFields = { connection: 'Connection', queue: 'Queue names', env: 'Environment' } as const;
const numberFields = { processes: 'Processes', backoff: 'Backoff', sleep: 'Sleep', rest: 'Rest', timeout: 'Timeout', tries: 'Tries', memory: 'Memory (MB)' } as const;

function Worker({worker, panel}: {worker: QueueWorker, panel: PanelProps}) {
  const [draft, setDraft] = useState<QueueSettings>();
  const current = draft ?? worker.settings;
  const dirty = JSON.stringify(current) !== JSON.stringify(worker.settings);
  const update = <K extends keyof QueueSettings>(key: K, value: QueueSettings[K]) => setDraft({...current, [key]: value});
  return <Card variant="outline" className="space-y-4">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <div className="flex flex-wrap items-center gap-2"><Heading level={3}>{worker.project_name}</Heading><Badge color={worker.running ? 'emerald' : 'zinc'}>{worker.running ? 'Running' : 'Stopped'}</Badge><Badge>PHP {worker.php_version}</Badge></div>
      <div className="flex flex-wrap gap-2">
        <Button size="sm" onClick={() => panel.navigate('logs', worker.log_id)}>View log</Button>
        {dirty && <><Button size="sm" onClick={() => setDraft(undefined)}>Reset</Button><Button size="sm" variant="primary" disabled={!panel.token}
          onClick={() => run(panel, async () => { await saveQueueSettings(worker.project_name, current, panel.token); setDraft(undefined); })}>Save</Button></>}
        <Button size="sm" disabled={!panel.token} variant={worker.running ? 'danger' : 'primary'} onClick={() => run(panel, () => (worker.running ? stopQueue : startQueue)(worker.project_name, panel.token))}>{worker.running ? 'Stop' : 'Start'}</Button>
      </div>
    </div>
    <div className="grid gap-2 sm:grid-cols-3 lg:grid-cols-6">
      {(Object.keys(textFields) as (keyof typeof textFields)[]).map(key => <Input key={key} size="sm" label={textFields[key]} value={current[key]} onChange={event => update(key, event.currentTarget.value)} />)}
      {(Object.keys(numberFields) as (keyof typeof numberFields)[]).map(key => <Input key={key} size="sm" type="number" min={key === 'processes' || key === 'timeout' || key === 'memory' ? 1 : 0} max={key === 'processes' ? 32 : 999999} label={numberFields[key]} value={current[key]} onChange={event => update(key, Number(event.currentTarget.value))} />)}
      <Switch label="Force" checked={current.force} onCheckedChange={value => update('force', value)} />
    </div>
    <Raw>{worker.command || worker.project_path}</Raw>
  </Card>;
}

export function Queues(props: PanelProps) {
  const items = useList(queueWorkers, props);
  return <section className="space-y-3"><Heading level={2} size="lg">Queue workers</Heading>
    {items.length ? items.map(worker => <Worker key={worker.project_name} worker={worker} panel={props} />) : <Text>No PHP queue workers are linked.</Text>}
  </section>;
}
