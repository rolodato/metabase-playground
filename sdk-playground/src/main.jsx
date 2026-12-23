import {
  CollectionBrowser,
  InteractiveDashboard,
  InteractiveQuestion,
  MetabaseProvider,
  StaticDashboard,
  StaticQuestion,
} from "@metabase/embedding-sdk-react";
import { Component, useEffect, useState } from "react";
import { createRoot } from "react-dom/client";
import "./style.css";

const { VITE_APP_METABASE_INSTANCE_URL, VITE_APP_BACKEND_URL } = import.meta.env;
const ssoURL = `${VITE_APP_BACKEND_URL}/api/sso/metabase`;

// At module level: a new object on each render would start the login again.
const authConfig = {
  metabaseInstanceUrl: VITE_APP_METABASE_INSTANCE_URL,
  jwtProviderUri: ssoURL,
  fetchRequestToken: () => fetch(ssoURL).then((res) => res.json()),
};

const VIEWS = {
  browse: {
    label: "Browse collections",
    Component: CollectionBrowser,
    name: "CollectionBrowser",
    prop: "collectionId",
    id: "root",
  },
  dashboard: {
    label: "Interactive dashboard",
    Component: InteractiveDashboard,
    name: "InteractiveDashboard",
    prop: "dashboardId",
    id: "1",
  },
  "static-dashboard": {
    label: "Static dashboard",
    Component: StaticDashboard,
    name: "StaticDashboard",
    prop: "dashboardId",
    id: "1",
  },
  question: {
    label: "Interactive question",
    Component: InteractiveQuestion,
    name: "InteractiveQuestion",
    prop: "questionId",
    id: "1",
  },
  "static-question": {
    label: "Static question",
    Component: StaticQuestion,
    name: "StaticQuestion",
    prop: "questionId",
    id: "1",
  },
  new: {
    label: "Create a question",
    Component: InteractiveQuestion,
    name: "InteractiveQuestion",
    prop: "questionId",
    id: "new",
  },
};

// The URL is the state: #dashboard/1
function parseHash() {
  const [view, id] = location.hash.slice(1).split("/");
  return VIEWS[view] ? { view, id: id || VIEWS[view].id } : { view: "browse", id: "root" };
}

const open = (view, id = VIEWS[view].id) => {
  location.hash = `${view}/${id}`;
};

function openItem(item) {
  if (item.model === "dashboard") open("dashboard", item.id);
  else if (item.model !== "collection") open("question", item.id);
}

class ErrorBoundary extends Component {
  state = { error: null };
  static getDerivedStateFromError = (error) => ({ error });
  render = () => (this.state.error ? <pre className="error">{this.state.error.message}</pre> : this.props.children);
}

function App() {
  const [{ view, id }, setRoute] = useState(parseHash);
  useEffect(() => {
    const onChange = () => setRoute(parseHash());
    addEventListener("hashchange", onChange);
    return () => removeEventListener("hashchange", onChange);
  }, []);

  const { Component: SDKComponent, name, prop } = VIEWS[view];
  const value = /^\d+$/.test(id) ? Number(id) : id;
  const props = { [prop]: value, ...(view === "browse" && { onClick: openItem }) };

  return (
    <>
      <nav>
        <h1>SDK playground</h1>
        {Object.entries(VIEWS).map(([key, { label }]) => (
          <button key={key} aria-current={key === view} onClick={() => open(key)}>
            {label}
          </button>
        ))}
        <form
          key={`${view}/${id}`}
          onSubmit={(e) => {
            e.preventDefault();
            open(view, new FormData(e.target).get("id").trim() || undefined);
          }}
        >
          <label>
            {prop}
            <input name="id" defaultValue={id} />
          </label>
        </form>
        <code>{`<${name} ${prop}={${JSON.stringify(value)}} />`}</code>
      </nav>
      <main>
        <ErrorBoundary key={`${view}/${id}`}>
          <SDKComponent {...props} />
        </ErrorBoundary>
      </main>
    </>
  );
}

createRoot(document.getElementById("root")).render(
  <MetabaseProvider authConfig={authConfig}>
    <App />
  </MetabaseProvider>,
);
