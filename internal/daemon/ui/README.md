# HerdLite Debug

React and Flux UI for the embedded HerdLite dashboard. The Go daemon serves
the built assets at `/app/` and owns the mail, dump, log, queue and event APIs.

```sh
npm ci
npm run check
npm run build
```

The parent build embeds `dist/`. The frontend does not require a separate
production server or a Laravel Go dependency.
