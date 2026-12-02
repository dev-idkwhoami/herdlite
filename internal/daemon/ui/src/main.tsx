import { createRoot } from 'react-dom/client';
import { FluxProvider } from '@fluxui-dev/react';
import App from './App';
import './dashboard.css';

const root = document.getElementById('app');
if (root) createRoot(root).render(<FluxProvider><App /></FluxProvider>);
