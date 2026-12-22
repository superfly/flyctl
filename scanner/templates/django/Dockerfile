{{ if .pinnedPythonVersion -}}
# TODO: Change to an officially released version of Python before deploying to production.
{{ end -}}
ARG PYTHON_VERSION={{ .pythonVersion }}-slim

FROM python:${PYTHON_VERSION}

ENV PYTHONDONTWRITEBYTECODE 1
ENV PYTHONUNBUFFERED 1

{{ if .hasPostgres -}}
# install psycopg2 dependencies.
RUN apt-get update && apt-get install -y \
    libpq-dev \
    gcc \
    && rm -rf /var/lib/apt/lists/*

{{ end -}}

RUN mkdir -p /code

WORKDIR /code

{{ if .pipenv -}}
RUN pip install pipenv
COPY Pipfile Pipfile.lock /code/
RUN pipenv install --deploy --system
{{ else if .pipenvUnlocked -}}
RUN pip install pipenv
COPY Pipfile /code/
RUN pipenv install --system --skip-lock
{{ else if .poetry -}}
RUN pip install poetry
COPY pyproject.toml poetry.lock /code/
RUN poetry config virtualenvs.create false
RUN poetry install --only main --no-root --no-interaction
{{ else if .poetryUnlocked -}}
RUN pip install poetry
COPY pyproject.toml /code/
RUN poetry config virtualenvs.create false
RUN poetry install --only main --no-root --no-interaction
{{ else if .uvLock -}}
RUN pip install uv
COPY pyproject.toml uv.lock /code/
RUN uv sync --frozen --no-install-project --no-dev
ENV PATH="/code/.venv/bin:$PATH"
{{ else if .pyproject -}}
RUN pip install uv
COPY pyproject.toml /code/
RUN uv pip install --system --no-cache -r pyproject.toml
{{ else if .pipIncludes -}}
COPY . /code
RUN pip install --upgrade pip && pip install -r {{ .requirementsFile }} --no-cache-dir
{{ else -}}
COPY {{ .requirementsFile }} /tmp/{{ .requirementsFile }}
RUN set -ex && \
    pip install --upgrade pip && \
    pip install -r /tmp/{{ .requirementsFile }} && \
    rm -rf /root/.cache/
{{ end -}}

{{ if not .pipIncludes -}}
COPY . /code
{{ end -}}
{{ if .collectStatic }}
{{ if not .hasRandomSecretKey -}}
ENV SECRET_KEY "{{ .randomSecretKey }}"
{{ end -}}
RUN python manage.py collectstatic --noinput
{{ end }}
EXPOSE {{ .port }}

CMD {{ .cmd }}
