import { Badge, Button, Callout, Heading } from '@fluxui-dev/react';
import { useEffect, useRef, useState } from 'react';
import { clearDumpsBefore, session, type EventMessage, type View } from './lib/api';
import { Dumps, Logs, Mail, Queues, type PanelProps } from './Views';

const labels = {mail: 'Mail', dumps: 'Dumps', logs: 'Logs', queues: 'Queues'};

function currentRoute() {
  const [, , name, segment] = location.pathname.split('/');
  const view: View = name && Object.hasOwn(labels, name) ? name as View : 'mail';
  let id = '';
  try { id = decodeURIComponent(segment ?? ''); } catch { /* malformed URI */ }
  return {view, id};
}

export default function App() {
  const [route, setRoute] = useState(currentRoute);
  const [token, setToken] = useState('');
  const tokenRef = useRef('');
  const [revision, setRevision] = useState(0);
  const [status, setStatus] = useState('Connecting');
  const [error, setError] = useState('');
  const [autoClear, setAutoClear] = useState(() => localStorage.getItem('herdlite.dumps.auto-clear') === 'true');
  const autoClearRef = useRef(autoClear);
  const [dark, setDark] = useState(() => {
    const saved = localStorage.getItem('herdlite.theme');
    return saved === 'dark' || (saved !== 'light' && matchMedia('(prefers-color-scheme: dark)').matches);
  });

  const fail = (failure: unknown) => setError(failure instanceof Error ? failure.message : String(failure));
  const refresh = () => setRevision(value => value + 1);
  const navigate = (view: View, id = '') => {
    history.pushState(null, '', `/app/${view}${id ? `/${encodeURIComponent(id)}` : ''}`);
    setRoute({view, id});
    setError('');
  };

  useEffect(() => {
    document.documentElement.classList.toggle('dark', dark);
    document.documentElement.style.colorScheme = dark ? 'dark' : 'light';
  }, [dark]);

  useEffect(() => {
    let closed = false;
    let socket: WebSocket | undefined;
    let reconnect: ReturnType<typeof setTimeout> | undefined;
    let cleanup: ReturnType<typeof setTimeout> | undefined;
    let threshold = Infinity;
    void session().then(({token: value}) => {
      if (!closed) { tokenRef.current = value; setToken(value); }
    }).catch(fail);
    const onPop = () => setRoute(currentRoute());
    addEventListener('popstate', onPop);
    const connect = () => {
      if (closed) return;
      socket = new WebSocket(`${location.protocol === 'https:' ? 'wss:' : 'ws:'}//${location.host}/api/events`);
      socket.onopen = () => { if (!closed) { setStatus('Live'); refresh(); } };
      socket.onclose = () => {
        if (!closed) { setStatus('Reconnecting'); reconnect = setTimeout(connect, 1000); }
      };
      socket.onmessage = ({data}) => {
        if (closed) return;
        try {
          const event = JSON.parse(data) as EventMessage;
          const id = Number(event.id);
          if (event.type === 'dump.created' && autoClearRef.current && tokenRef.current && Number.isInteger(id) && id > 0) {
            threshold = Math.min(threshold, id);
            clearTimeout(cleanup);
            cleanup = setTimeout(() => {
              const target = threshold;
              threshold = Infinity;
              if (autoClearRef.current) void clearDumpsBefore(target, tokenRef.current).then(refresh).catch(fail);
            }, 250);
          }
          refresh();
        } catch { /* ignore malformed local events */ }
      };
    };
    connect();
    return () => {
      closed = true;
      clearTimeout(reconnect);
      clearTimeout(cleanup);
      socket?.close();
      removeEventListener('popstate', onPop);
    };
  }, []);

  const props: PanelProps = {id: route.id, revision, token, fail, refresh, navigate};
  return (
    <div className="mx-auto min-h-screen max-w-[100rem] p-4 sm:p-6">
      <header className="mb-6 flex flex-wrap items-center justify-between gap-4 border-b border-zinc-200 pb-4 dark:border-zinc-800">
        <div className="flex items-center gap-3">
          <img alt="" className="size-8 dark:hidden" src={`${import.meta.env.BASE_URL}logo.svg`} />
          <img alt="" className="hidden size-8 dark:block" src={`${import.meta.env.BASE_URL}logo-dark.svg`} />
          <Heading level={1} size="xl">HerdLite Debug</Heading>
        </div>
        <nav aria-label="Debug views" className="flex flex-wrap gap-1">
          {(Object.keys(labels) as View[]).map(view => (
            <Button key={view} size="sm" href={`/app/${view}`} aria-current={route.view === view ? 'page' : undefined}
              onClick={event => { if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return; event.preventDefault(); navigate(view); }}
              variant={route.view === view ? 'filled' : 'ghost'}>{labels[view]}</Button>
          ))}
        </nav>
        <div className="flex items-center gap-2">
          <Badge color={status === 'Live' ? 'emerald' : 'amber'}>{status}</Badge>
          <Button size="sm" onClick={refresh}>Refresh</Button>
          <Button size="sm" onClick={() => { localStorage.setItem('herdlite.theme', dark ? 'light' : 'dark'); setDark(!dark); }}>{dark ? 'Light' : 'Dark'}</Button>
        </div>
      </header>
      {error && <Callout className="mb-4" role="alert" variant="danger" text={error} />}
      <main>
        {route.view === 'mail' && <Mail {...props} />}
        {route.view === 'dumps' && <Dumps {...props} autoClear={autoClear} setAutoClear={value => {
          autoClearRef.current = value; setAutoClear(value); localStorage.setItem('herdlite.dumps.auto-clear', String(value));
        }} />}
        {route.view === 'logs' && <Logs {...props} />}
        {route.view === 'queues' && <Queues {...props} />}
      </main>
    </div>
  );
}
