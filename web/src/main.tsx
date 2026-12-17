import React from 'react';
import ReactDOM from 'react-dom/client';
import { App } from './App';
import './styles.css';

try {
  if (localStorage.getItem('nzbduck-theme') === 'light') {
    document.documentElement.setAttribute('data-theme', 'light');
  }
} catch {
  // Ignore storage restrictions
}

ReactDOM.createRoot(document.getElementById('root')!).render(
  <React.StrictMode>
    <App />
  </React.StrictMode>,
);
