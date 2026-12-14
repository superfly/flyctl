import os

SECRET_KEY = os.environ["SECRET_KEY"]
ALLOWED_HOSTS = [".fly.dev"]
ROOT_URLCONF = "project.urls"
