# syntax=docker/dockerfile:1

ARG PYTHON_VERSION={{ .pythonVersion }}

FROM python:${PYTHON_VERSION}-slim

LABEL fly_launch_runtime="flask"

WORKDIR /code

{{ if .pipIncludes -}}
COPY . .
{{ else -}}
COPY requirements.txt requirements.txt
{{ end -}}
RUN pip3 install -r requirements.txt

{{ if not .pipIncludes -}}
COPY . .
{{ end -}}

EXPOSE 8080

CMD [ "python3", "-m" , "flask", "run", "--host=0.0.0.0", "--port=8080"]
